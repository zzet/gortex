//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// ambiguousCallTree is a repository with a call of AddNode on a value of an
// unknown type. Several of its types declare that method, so a whole index
// leaves the call unresolved.
func ambiguousCallTree(t *testing.T, root string) {
	t.Helper()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.22\n")
	writeFileMk(t, filepath.Join(root, "use", "use.go"), "package use\n\nimport \"example.org/missing\"\n\nfunc Use() {\n\tx := missing.New()\n\tx.AddNode()\n}\n")
	writeFileMk(t, filepath.Join(root, "use", "near.go"), "package use\n\ntype near struct{}\n\nfunc (near) AddNode() {}\n\ntype other struct{}\n\nfunc (other) AddNode() {}\n")
	writeFileMk(t, filepath.Join(root, "store", "store.go"), "package store\n\ntype Fake struct{}\n\nfunc (Fake) AddNode() {}\n")
}

func ambiguousCallIndexer(t *testing.T, repos ...config.RepoEntry) (*MultiIndexer, graph.Store) {
	t.Helper()
	cfg := &config.GlobalConfig{Repos: repos}
	cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, cfg.Save())
	manager, err := config.NewConfigManager(cfg.ConfigPath())
	require.NoError(t, err)
	_, store := newSQLiteIndexer(t)
	reg := newTestRegistry()
	reg.Register(languages.NewRazorExtractor())
	reg.Register(languages.NewKotlinExtractor())
	reg.Register(languages.NewJavaExtractor())
	reg.Register(languages.NewScalaExtractor())
	reg.Register(languages.NewPythonExtractor())
	mi := NewMultiIndexer(store, reg, search.NewNull(), manager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err = mi.IndexAll()
	require.NoError(t, err)
	return mi, store
}

func callRows(store graph.Store) []string {
	var rows []string
	for _, e := range store.AllEdges() {
		switch e.Kind {
		case graph.EdgeCalls, graph.EdgeReads, graph.EdgeArgOf, graph.EdgeTests, graph.EdgeCrossRepoCalls:
			rows = append(rows, fmt.Sprintf("%s -%s-> %s @%d origin=%s confidence=%.2f cross=%v", e.From, e.Kind, e.To, e.Line, e.Origin, e.Confidence, e.CrossRepo))
		}
	}
	slices.Sort(rows)
	return rows
}

func callTargets(store graph.Store, caller string) map[int]string {
	out := make(map[int]string)
	for _, e := range store.GetOutEdges(caller) {
		if e.Kind == graph.EdgeCalls {
			out[e.Line] = e.To
		}
	}
	return out
}

// A save of a file that declares the method, and a start that resolves the
// whole workspace again, leave the call of an untouched file unresolved.
func TestSaveKeepsAmbiguousMethodCallsUnresolved(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, mi *MultiIndexer, root string){
		"save": func(t *testing.T, mi *MultiIndexer, root string) {
			path := filepath.Join(root, "store", "store.go")
			writeFile(t, path, "package store\n\ntype Fake struct{}\n\nfunc (Fake) AddNode() {}\n\nfunc Added() {}\n")
			_, err := mi.IncrementalReindexRepo("repo", []string{path})
			require.NoError(t, err)
		},
		"save of a new method": func(t *testing.T, mi *MultiIndexer, root string) {
			path := filepath.Join(root, "store", "more.go")
			writeFile(t, path, "package store\n\ntype More struct{}\n\nfunc (More) AddNode() {}\n")
			_, err := mi.IncrementalReindexRepo("repo", []string{path})
			require.NoError(t, err)
		},
		"start": func(t *testing.T, mi *MultiIndexer, _ string) {
			require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			ambiguousCallTree(t, root)
			entry := config.RepoEntry{Name: "repo", Path: root}
			mi, store := ambiguousCallIndexer(t, entry)
			change(t, mi, root)

			to, called := callTargets(store, "repo/use/use.go::Use")[7]
			require.True(t, called)
			require.True(t, graph.IsUnresolvedTarget(to), "bound to %s", to)
			_, fresh := ambiguousCallIndexer(t, entry)
			require.Equal(t, callRows(fresh), callRows(store))
		})
	}
}

// With two repositories a call into the imported one still binds across, after
// an index and after a save of either side. A method that several types of the
// caller's own repository declare too stays unresolved.
func TestSaveKeepsCrossRepositoryCalls(t *testing.T) {
	app, lib := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(app, "go.mod"), "module example.org/app\n\ngo 1.22\n")
	appFile := filepath.Join(app, "main.go")
	appText := "package app\n\nimport \"example.org/lib/names\"\n\nfunc Use() {\n\tfor _, v := range names.All() {\n\t\tv.Hello()\n\t\tv.Close()\n\t}\n}\n"
	writeFile(t, appFile, appText)
	writeFileMk(t, filepath.Join(app, "own", "own.go"), "package own\n\ntype A struct{}\n\nfunc (A) Close() {}\n\ntype B struct{}\n\nfunc (B) Close() {}\n")
	writeFile(t, filepath.Join(lib, "go.mod"), "module example.org/lib\n\ngo 1.22\n")
	libFile := filepath.Join(lib, "names", "names.go")
	libText := "package names\n\ntype V struct{}\n\nfunc (V) Hello() {}\n\nfunc (V) Close() {}\n\nfunc All() []V { return nil }\n"
	writeFileMk(t, libFile, libText)
	repos := []config.RepoEntry{{Name: "app", Path: app, Workspace: "shared"}, {Name: "lib", Path: lib, Workspace: "shared"}}

	mi, store := ambiguousCallIndexer(t, repos...)
	imports := func() []string {
		var out []string
		for _, e := range store.GetOutEdges("app/main.go") {
			if e.Kind == graph.EdgeImports {
				out = append(out, e.To)
			}
		}
		return out
	}
	checkCalls := func(t *testing.T) {
		t.Helper()
		t.Logf("imports: %s\ncalls:\n%s", strings.Join(imports(), ", "), strings.Join(callRows(store), "\n"))
		got := callTargets(store, "app/main.go::Use")
		require.Equal(t, "lib/names/names.go::All", got[6])
		require.Equal(t, "lib/names/names.go::V.Hello", got[7])
		require.Contains(t, got, 8)
		require.True(t, graph.IsUnresolvedTarget(got[8]), "bound to %s", got[8])
		_, fresh := ambiguousCallIndexer(t, repos...)
		require.Equal(t, callRows(fresh), callRows(store))
	}
	check := func(t *testing.T) {
		t.Helper()
		checkCalls(t)
		require.True(t, slices.ContainsFunc(imports(), func(to string) bool { return strings.HasPrefix(to, "lib/names/") }))
	}
	t.Run("index", check)
	t.Run("save of the library", func(t *testing.T) {
		writeFile(t, libFile, libText+"\nfunc Added() {}\n")
		_, err := mi.IncrementalReindexRepo("lib", []string{libFile})
		require.NoError(t, err)
		check(t)
	})
	t.Run("save of the caller", func(t *testing.T) {
		writeFile(t, appFile, appText+"\nfunc Added() {}\n")
		_, err := mi.IncrementalReindexRepo("app", []string{appFile})
		require.NoError(t, err)
		// The import itself loses its link into the other repository here: a
		// save looks for the imported folder only in the file's own repository.
		checkCalls(t)
	})
}

// Calls into other folders that the main resolver leaves open: a Razor
// component calls another one without an import, and a method with overloads is
// several to it. Such a call has its link after a start and after a save if one
// place declares the name. It stays open if two do, and if the receiver has a
// type from elsewhere.
func TestSaveKeepsCallsAcrossFolders(t *testing.T) {
	for name, tc := range map[string]struct {
		page, text, comment string
		others              []string // path, text, ...
		want                map[int]string
	}{
		"razor": {
			"ui/Page.razor", "@code {\n    private Grid grid;\n    private Chart chart;\n\n    private void Use()\n    {\n        grid.Refresh();\n        chart.Reset();\n    }\n}\n", "\n<p>More</p>\n",
			[]string{
				"parts/Grid.razor", "@code {\n    public void Refresh() {}\n\n    public void Reset() {}\n}\n",
				"charts/Chart.razor", "@code {\n    public void Reset() {}\n}\n",
			},
			map[int]string{7: "repo/parts/Grid.razor", 8: "unresolved::"},
		},
		"kotlin": {
			"ui/Page.kt", "package ui\n\nfun use() {\n    refresh(1)\n    reset()\n    named(\"a\")\n}\n", "\n// More.\n",
			[]string{
				"parts/Grid.kt", "package parts\n\nclass Grid\n\nfun Grid.refresh(a: Int) {}\n\nfun Grid.refresh(a: Int, b: Int) {}\n\nfun Grid.reset() {}\n\nfun named(a: String) {}\n\nfun Grid.named(a: Int) {}\n\nfun Grid.named(a: Int, b: Int) {}\n",
				"charts/Chart.kt", "package charts\n\nclass Chart {\n    fun reset() {}\n}\n",
			},
			map[int]string{4: "repo/parts/Grid.kt::Grid.refresh", 5: "unresolved::", 6: "unresolved::"},
		},
		"java": {
			"ui/Page.java", "package ui;\n\nclass Page {\n    private Logger log;\n\n    void use(Iterable<Object> rows) {\n        rows.forEach(row ->\n            row.refresh(1));\n        log.refresh(1);\n    }\n}\n", "\n// More.\n",
			[]string{
				"parts/Grid.java", "package parts;\n\nclass Grid {\n    void refresh(int a) {}\n\n    void refresh(int a, int b) {}\n}\n",
			},
			map[int]string{8: "repo/parts/Grid.java::Grid.refresh", 9: "unresolved::"},
		},
		"scala": {
			"ui/Page.scala", "package ui\n\nobject Page {\n  def use(x: Any): Unit = {\n    x.refresh(1)\n    os.read(\"a\")\n  }\n}\n", "\n// More.\n",
			[]string{
				"parts/Grid.scala", "package parts\n\nclass Grid {\n  def refresh(a: Int): Unit = {}\n\n  def refresh(a: Int, b: Int): Unit = {}\n\n  def read(a: String): Unit = {}\n\n  def read(a: String, b: Int): Unit = {}\n}\n",
				"files/read.scala", "package os\n\nobject read {\n  def apply(path: String): String = path\n}\n",
			},
			map[int]string{5: "repo/parts/Grid.scala::Grid.refresh", 6: "unresolved::"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			page := filepath.Join(root, filepath.FromSlash(tc.page))
			writeFileMk(t, page, tc.text)
			for i := 0; i < len(tc.others); i += 2 {
				writeFileMk(t, filepath.Join(root, filepath.FromSlash(tc.others[i])), tc.others[i+1])
			}
			mi, store := ambiguousCallIndexer(t, config.RepoEntry{Name: "repo", Path: root})
			check := func(t *testing.T) {
				t.Helper()
				got := make(map[int]string)
				for _, e := range store.AllEdges() {
					if e.Kind == graph.EdgeCalls && e.FilePath == "repo/"+tc.page {
						got[e.Line] = e.To
					}
				}
				for line, target := range tc.want {
					require.Contains(t, got, line)
					require.True(t, strings.HasPrefix(got[line], target), "line %d is bound to %s", line, got[line])
					require.NotContains(t, got[line], "_L", "only the first overload has no line in its ID")
				}
			}
			t.Run("start", func(t *testing.T) {
				require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
				check(t)
			})
			t.Run("save", func(t *testing.T) {
				writeFile(t, page, tc.text+tc.comment)
				_, err := mi.IncrementalReindexRepo("repo", []string{page})
				require.NoError(t, err)
				check(t)
			})
		})
	}
}

// A bare Go name never means a method, nor a function of another package that is
// not imported with a dot, whatever carries it: not in a whole index, nor after
// saves of the caller, of the methods, or of a file that adds or takes away
// some. `append` stays the builtin, for the call and for the values passed to it.
func TestSavesKeepBareNamesInTheirPackage(t *testing.T) {
	const use = "package use\n\nfunc Use(ids []int, id int) []int {\n\tids = append(ids, id)\n\tcount := len(ids)\n\tflush, Show := func(n int) {}, func(n int) {}\n\tflush(count)\n\tShow(count)\n\tshow(count)\n\treturn ids\n}\n\nfunc show(n int) {}\n"
	methods := func(pkg, typ string) string {
		text := "package " + pkg + "\n\ntype " + typ + " struct{}\n"
		for _, method := range []string{"append(ids []int, id int)", "len(ids []int)", "count()", "flush(n int)"} {
			text += "\nfunc (" + typ + ") " + method + " {}\n"
		}
		return text
	}
	const own = "\ntype own struct{}\n\nfunc (own) append(ids []int, id int) {}\n\nfunc (own) len(ids []int) {}\n"
	const functions = "\nfunc append(ids []int, id int) {}\n\nfunc count() {}\n\nfunc flush(n int) {}\n\nfunc Show(n int) {}\n"
	r := newLinkRepo(t, map[string]string{
		"go.mod": "module example.test/app\n\ngo 1.24\n", "use/use.go": use,
		"use/near.go": methods("use", "near"), "store/store.go": methods("store", "Far") + functions,
		"dot/dot.go": "package dot\n\nimport . \"example.test/app/store\"\n\nfunc Use(count int) {\n\tShow(count)\n}\n",
	})
	for _, saved := range []map[string]string{
		nil,
		{"use/use.go": use + own},
		{"use/near.go": methods("use", "near") + "\nfunc (near) more() {}\n"},
		{"store/store.go": methods("store", "Far") + functions + "\nfunc (Far) more() {}\n"},
		{"use/more.go": methods("use", "other")},
		{"use/use.go": use, "use/near.go": ""},
	} {
		if saved != nil {
			r.save(saved)
		}
		for _, e := range r.store.AllEdges() {
			target, _, _ := strings.Cut(e.To, "#param:")
			if n := r.store.GetNode(target); e.FilePath == "repo/use/use.go" && e.Line <= strings.Count(use, "\n") && n != nil &&
				(n.Kind == graph.KindMethod || n.FilePath == "repo/store/store.go") {
				t.Errorf("after saving %v, line %d: %s -%s-> %s", slices.Sorted(maps.Keys(saved)), e.Line, e.From, e.Kind, e.To)
			}
		}
		r.requireEdge("repo/use/use.go::Use -calls-> repo::builtin::go::append")
		r.requireEdge("repo/use/use.go::Use#param:id -arg_of-> repo::builtin::go::append")
		r.requireEdge("repo/use/use.go::Use -calls-> repo/use/use.go::show")
		r.requireEdge("repo/dot/dot.go::Use -calls-> repo/store/store.go::Show")
		r.requireEdge("repo/dot/dot.go::Use#param:count -arg_of-> repo/store/store.go::Show#param:n")
		r.requireFresh()
	}
}

// The launch of a method, and the write of a member that has its name, follow
// the method into another file as in a whole index.
func TestSaveMovesTheLaunchOfAMethod(t *testing.T) {
	const fill = "package shapes\n\nfunc (b *Box) Fill() {}\n"
	r := newLinkRepo(t, map[string]string{
		"go.mod": "module example.test/shapes\n\ngo 1.24\n", "box.go": linkType, "fill.go": fill,
		"use.go": "package shapes\n\nfunc Use(b *Box, v *Other) {\n\tgo b.Fill()\n\tv.Fill = nil\n}\n",
	})
	r.requireEdge("repo/use.go::Use -spawns-> repo/fill.go::Box.Fill")
	r.save(map[string]string{"fill.go": linkOther, "moved.go": fill})
	r.requireEdge("repo/use.go::Use -spawns-> repo/moved.go::Box.Fill")
	r.requireFresh()
}

// A method passed as a value follows the method into another file, though a
// second type has a method of that name.
func TestSaveMovesTheValueOfAMethod(t *testing.T) {
	const fill = "package shapes\n\nfunc (b *Box) Fill() {}\n"
	r := newLinkRepo(t, map[string]string{
		"go.mod": "module example.test/shapes\n\ngo 1.24\n", "box.go": linkType, "fill.go": fill,
		"a.go":   "package shapes\n\ntype Pot struct{}\n\nfunc (p *Pot) Fill() {}\n",
		"use.go": "package shapes\n\ntype task struct{ run func() }\n\nfunc Use(b *Box) {\n\t_ = task{run: b.Fill}\n}\n",
	})
	r.requireEdge("repo/use.go::Use -references-> repo/fill.go::Box.Fill")
	r.save(map[string]string{"fill.go": linkOther, "moved.go": fill})
	r.requireEdge("repo/use.go::Use -references-> repo/moved.go::Box.Fill")
	r.requireFresh()
}

// Two folders have a type of the same name, and the caller's file imports one of them
// or neither. An index, a start and a save of the caller agree that a type which the
// file can't see isn't meant, and that a bare Python name is no function of another file.
func TestSaveAndStartDoNotGuessBetweenTypesOfOneName(t *testing.T) {
	for _, tc := range []struct {
		name, caller, file, text, save string
		files                          map[string]string
		// The line of each call and its target after a start and after a save, "" if it stays open.
		want map[int]string
	}{
		{
			name: "go", caller: "repo/run/run.go::Run", file: "run/run.go",
			text: "package run\n\nimport \"example.org/missing\"\n\nfunc Run() {\n\ts := missing.NewServer()\n\ts.Halt()\n}\n",
			save: "\nfunc Added() {}\n",
			files: map[string]string{
				"go.mod":         "module example.com/app\n\ngo 1.22\n",
				"fake/server.go": "package fake\n\ntype Server struct{}\n\nfunc (*Server) Halt() {}\n",
				"real/server.go": "package real\n\ntype Server struct{}\n\nfunc (*Server) Halt() {}\n",
			},
			want: map[int]string{7: ""},
		},
		{
			name: "python", caller: "repo/tests/test_run.py::test_run", file: "tests/test_run.py",
			text: "from pkg.nodes import Node\n\n\ndef test_run(session: Session):\n    n = Node()\n    n.attach(1)\n    session.flush_all()\n    meth(n)\n",
			save: "\n\ndef added():\n    pass\n",
			files: map[string]string{
				"pkg/__init__.py":   "",
				"pkg/nodes.py":      "class Node:\n    def attach(self, x):\n        return x\n",
				"other/nodes.py":    "class Node:\n    def attach(self, x):\n        return -x\n",
				"other/session.py":  "class Session:\n    def flush_all(self):\n        return 1\n",
				"more/session.py":   "class Session:\n    def flush_all(self):\n        return 2\n",
				"other/dispatch.py": "def meth(x):\n    return x\n",
			},
			want: map[int]string{6: "repo/pkg/nodes.py::Node.attach", 7: "", 8: ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for file, text := range tc.files {
				writeFileMk(t, filepath.Join(root, filepath.FromSlash(file)), text)
			}
			path := filepath.Join(root, filepath.FromSlash(tc.file))
			writeFileMk(t, path, tc.text)
			mi, store := ambiguousCallIndexer(t, config.RepoEntry{Name: "repo", Path: root})
			check := func(t *testing.T) {
				t.Helper()
				got := callTargets(store, tc.caller)
				for line, want := range tc.want {
					require.Contains(t, got, line)
					if want == "" {
						require.True(t, graph.IsUnresolvedTarget(got[line]), "line %d bound to %s", line, got[line])
					} else {
						require.Equal(t, want, got[line])
					}
				}
			}
			t.Run("save", func(t *testing.T) {
				writeFile(t, path, tc.text+tc.save)
				_, err := mi.IncrementalReindexRepo("repo", []string{path})
				require.NoError(t, err)
				check(t)
			})
			t.Run("start", func(t *testing.T) {
				require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
				check(t)
			})
		})
	}
}
