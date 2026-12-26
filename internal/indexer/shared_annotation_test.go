//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type annotationRepo struct {
	t      *testing.T
	sqlite bool
	store  graph.Store
	mi     *MultiIndexer
	root   string
	files  map[string]string
}

func newAnnotationRepo(t *testing.T, sqlite bool, files map[string]string) *annotationRepo {
	t.Helper()
	r := &annotationRepo{t: t, sqlite: sqlite, root: t.TempDir(), files: map[string]string{}}
	for name, content := range files {
		r.files[name] = content
		writeFile(t, filepath.Join(r.root, name), content)
	}
	if sqlite {
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "annotations.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		r.store = store
	} else {
		r.store = graph.New()
	}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: r.root, Name: "repo"}})
	registry := parser.NewRegistry()
	registry.Register(languages.NewJavaExtractor())
	registry.Register(languages.NewPythonExtractor())
	registry.Register(languages.NewKotlinExtractor())
	registry.Register(languages.NewCSharpExtractor())
	registry.Register(languages.NewPHPExtractor())
	registry.Register(languages.NewRustExtractor())
	registry.Register(languages.NewTypeScriptExtractor())
	registry.Register(languages.NewSwiftExtractor())
	registry.Register(languages.NewScalaExtractor())
	r.mi = NewMultiIndexer(r.store, registry, search.NewNull(), cm, zap.NewNop())
	_, err := r.mi.IndexAll()
	require.NoError(t, err)
	r.mi.ResetBatch()
	return r
}

func (r *annotationRepo) change(changed map[string]string) []string {
	r.t.Helper()
	var paths []string
	for name, content := range changed {
		path := filepath.Join(r.root, name)
		if content == "" {
			delete(r.files, name)
			require.NoError(r.t, os.Remove(path))
		} else {
			r.files[name] = content
			writeFile(r.t, path, content)
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

// saveBatch returns the names of the files that the batch read again.
func (r *annotationRepo) saveBatch(changed map[string]string) []string {
	r.t.Helper()
	paths := r.change(changed)
	result, err := r.mi.GetIndexer("repo").IncrementalReindexPaths(r.root, paths)
	require.NoError(r.t, err)
	var read []string
	for _, path := range result.ReparsedFiles {
		read = append(read, filepath.Base(path))
	}
	slices.Sort(read)
	return read
}

func (r *annotationRepo) saveSingle(name, content string) {
	r.t.Helper()
	paths := r.change(map[string]string{name: content})
	require.NoError(r.t, r.mi.GetIndexer("repo").IndexFile(paths[0]))
}

func (r *annotationRepo) deleteSingle(name string) {
	r.t.Helper()
	paths := r.change(map[string]string{name: ""})
	r.mi.GetIndexer("repo").EvictFile(paths[0])
}

func (r *annotationRepo) annotations() []string {
	var out []string
	shared := map[string]bool{}
	for _, n := range r.store.AllNodes() {
		if n.Meta["kind"] == "annotation" {
			shared[n.ID] = true
			out = append(out, fmt.Sprintf("node %s @%s:%d-%d", n.ID, n.FilePath, n.StartLine, n.EndLine))
		}
	}
	for _, e := range r.store.AllEdges() {
		if e.Kind == graph.EdgeAnnotated || shared[e.To] {
			out = append(out, fmt.Sprintf("%s %s -> %s @%s:%d", e.Kind, e.From, e.To, e.FilePath, e.Line))
		}
	}
	slices.Sort(out)
	return out
}

func (r *annotationRepo) requireFresh(step string) {
	r.t.Helper()
	require.Equal(r.t, newAnnotationRepo(r.t, r.sqlite, r.files).annotations(), r.annotations(), step)
}

func annotatedJava(class string, methods ...string) string {
	out := "package app;\n\nimport org.junit.jupiter.api.Test;\n\nclass " + class + " {\n"
	for _, m := range methods {
		out += "    @Test\n    void " + m + "() {\n    }\n\n"
	}
	return out + "}\n"
}

func annotatedPython(functions ...string) string {
	out := "from tenacity import retry\n\n"
	for _, f := range functions {
		out += "@retry\ndef " + f + "():\n    pass\n\n"
	}
	return out
}

func TestSharedAnnotationSurvivesSaves(t *testing.T) {
	cases := []struct {
		name, ext, comment, plain string
		source                    func(file string, names ...string) string
	}{
		{"java", ".java", "// note\n", "package app;\n\nclass Plain {\n}\n", annotatedJava},
		{"python", ".py", "# note\n", "def plain():\n    pass\n", func(_ string, names ...string) string { return annotatedPython(names...) }},
	}
	for _, tc := range cases {
		for _, sqlite := range []bool{false, true} {
			for _, single := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/sqlite=%t/single=%t", tc.name, sqlite, single), func(t *testing.T) {
					first, second, third := "First"+tc.ext, "Second"+tc.ext, "Third"+tc.ext
					r := newAnnotationRepo(t, sqlite, map[string]string{
						first:  tc.source("First", "one", "two"),
						second: tc.source("Second", "one", "two"),
						third:  tc.source("Third", "one", "two"),
					})
					save := func(step, name, content string) {
						t.Helper()
						if single {
							r.saveSingle(name, content)
						} else {
							r.saveBatch(map[string]string{name: content})
						}
						r.requireFresh(step)
					}
					save("owner", first, tc.comment+r.files[first])
					save("owner twice", first, tc.comment+r.files[first])
					save("second", second, tc.comment+r.files[second])
					save("third", third, tc.comment+r.files[third])
					save("third twice", third, tc.comment+r.files[third])
					save("new use", third, tc.source("Third", "one", "two", "three"))
					save("owner drops it", first, tc.plain)
					save("new owner again", second, tc.comment+r.files[second])
					rename := func(step, from, to string) {
						t.Helper()
						content := r.files[from]
						if single {
							r.deleteSingle(from)
							r.saveSingle(to, content)
						} else {
							r.saveBatch(map[string]string{from: "", to: content})
						}
						r.requireFresh(step)
					}
					rename("owner renamed to the largest path", second, "Zeta"+tc.ext)
					rename("renamed back to the smallest path", "Zeta"+tc.ext, second)
					save("smaller file uses it again", first, tc.source("First", "one"))
					r.saveBatch(map[string]string{first: tc.comment + r.files[first], second: tc.plain})
					r.requireFresh("batch with the owner")
					if single {
						r.deleteSingle(first)
					} else {
						r.saveBatch(map[string]string{first: ""})
					}
					r.requireFresh("owner deleted")
					save("last use dropped", third, tc.plain)
					require.Empty(t, r.annotations())
				})
			}
		}
	}
}

func TestDeletingTheAnnotationOwnerReadsNoOtherUse(t *testing.T) {
	// %[1]s is the name of the file's own declaration.
	for ext, source := range map[string]string{
		".java":  "class %[1]s {\n    @Deprecated\n    void m%[1]s() {\n    }\n}\n",
		".py":    "from tenacity import retry\n\n\n@retry\ndef m%[1]s():\n    pass\n",
		".kt":    "class %[1]s {\n    @Deprecated(\"old\")\n    fun m%[1]s() {\n    }\n}\n",
		".cs":    "class %[1]s\n{\n    [Obsolete]\n    void M%[1]s() {}\n}\n",
		".php":   "<?php\nclass %[1]s {\n    #[Deprecated]\n    function m%[1]s() {}\n}\n",
		".rs":    "#[inline]\nfn m%[1]s() {}\n",
		".ts":    "class %[1]s {\n  @Input()\n  m%[1]s() {}\n}\n",
		".swift": "class %[1]s {\n    @objc func m%[1]s() {}\n}\n",
		".scala": "class %[1]s {\n  @deprecated\n  def m%[1]s(): Unit = {}\n}\n",
	} {
		t.Run(ext[1:], func(t *testing.T) {
			files := map[string]string{}
			for _, name := range []string{"First", "Second", "Third", "Zeta"} {
				files[name+ext] = fmt.Sprintf(source, name)
			}
			first, second := "First"+ext, "Second"+ext
			r := newAnnotationRepo(t, true, files)
			require.NotEmpty(t, r.annotations())
			step := func(label string, changed map[string]string, read ...string) {
				t.Helper()
				got := r.saveBatch(changed)
				r.requireFresh(label)
				require.Equal(t, read, got, label)
			}
			step("owner deleted", map[string]string{first: ""})
			step("next owner deleted", map[string]string{second: ""})
			step("owner is back", map[string]string{first: files[first]}, first)
			step("deleted again, another use saved unchanged", map[string]string{first: "", "Zeta" + ext: files["Zeta"+ext]}, "Zeta"+ext)
		})
	}
}

func TestDeletingTheAnnotationOwnerReadsItsCallers(t *testing.T) {
	r := newAnnotationRepo(t, true, map[string]string{
		"First.java":  "class First {\n    @Deprecated\n    static void help() {\n    }\n}\n",
		"Second.java": "class Second {\n    @Deprecated\n    void run() {\n        First.help();\n    }\n}\n",
		"Third.java":  "class Third {\n    @Deprecated\n    void run() {\n    }\n}\n",
	})
	require.Equal(t, []string{"Second.java"}, r.saveBatch(map[string]string{"First.java": ""}))
	r.requireFresh("owner with a caller deleted")
}

// The type analysis links calls that a save alone cannot link, and it does not run
// after a save. So a file that is saved while a file it uses goes keeps its links.
func TestSavedFileKeepsItsLinksWhenAFileItUsesIsDeleted(t *testing.T) {
	for _, tc := range []struct{ name, use string }{
		{"owner of a shared annotation", ""},
		{"file with a called method", "        First.old();\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := "class User {\n    @Deprecated\n    int run(Reader in) {\n" + tc.use + "        return in.peek();\n    }\n}\n"
			reader := "class Reader {\n    int peek() {\n        return 0;\n    }\n}\n"
			r := newAnnotationRepo(t, true, map[string]string{
				"First.java":  "class First {\n    @Deprecated\n    static void old() {\n    }\n}\n",
				"Reader.java": reader,
				"Tree.java":   strings.ReplaceAll(reader, "Reader", "Tree"),
				"User.java":   user,
			})
			const caller, open, peek = "repo/User.java::User.run", "unresolved::*.peek", "repo/Reader.java::Reader.peek"
			targets := func() []string {
				var out []string
				for _, e := range r.store.GetOutEdges(caller) {
					if e.Kind == graph.EdgeCalls {
						out = append(out, e.To)
					}
				}
				return out
			}
			for _, e := range r.store.GetOutEdges(caller) {
				if e.Kind == graph.EdgeCalls && e.To == open {
					linked := *e
					linked.To, linked.Origin = peek, graph.OriginASTResolved
					r.store.ReindexEdge(&linked, open)
				}
			}
			require.Contains(t, targets(), peek)
			r.saveBatch(map[string]string{"First.java": "", "Reader.java": "// note\n" + reader, "User.java": "// note\n" + user})
			require.Contains(t, targets(), peek)
			require.NotContains(t, targets(), "repo/First.java::First.old")
			r.requireFresh("a used file deleted")
		})
	}
}

func TestSharedAnnotationOwnerLineIsItsFirstUse(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		t.Run(fmt.Sprintf("sqlite=%t", sqlite), func(t *testing.T) {
			nested := "package app;\n\nclass B {\n    @Deprecated\n    void old() {\n    }\n\n    @Deprecated\n    static class Inner {\n    }\n}\n"
			r := newAnnotationRepo(t, sqlite, map[string]string{
				"A.java": "package app;\n\n@Deprecated\nclass A {\n}\n",
				"B.java": nested,
			})
			r.saveBatch(map[string]string{"A.java": "package app;\n\nclass A {\n}\n"})
			r.requireFresh("moved to the nested file")
		})
	}
}

func TestSharedAnnotationSurvivesWorktreeEdits(t *testing.T) {
	f, _, l := mcpChainFixture(t, map[string]string{
		"go.mod":        "module example.com/fixture\n\ngo 1.24\n",
		"a/First.java":  annotatedJava("First", "one"),
		"b/Second.java": annotatedJava("Second", "one"),
		"c/Third.java":  annotatedJava("Third", "one"),
	}, false)
	steps := []struct{ label, path, source string }{
		{"owner", "a/First.java", "// note\n" + annotatedJava("First", "one")},
		{"owner drops it", "a/First.java", "class First {\n}\n"},
		{"new owner", "b/Second.java", "// note\n" + annotatedJava("Second", "one")},
		{"new owner deleted", "b/Second.java", ""},
	}
	for _, step := range steps {
		out := mcpEdit(t, l, f, func() {
			if step.source == "" {
				require.NoError(t, os.Remove(filepath.Join(f.worktree, step.path)))
				return
			}
			builderWriteFile(t, f.worktree, step.path, step.source)
		})
		require.NotNil(t, LastEditDeltaReport(), step.label)
		view := chainMaterialize(t, f)
		kindParityCheck(t, "shared-annotation/"+step.label, f.worktree, view.Reader,
			generationCovered(t, f.store, out.DirtyGenerationID), []string{step.path})
		view.Close()
	}
}

func TestSharedAnnotationSurvivesOwnerGrowingPastTheSizeLimit(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		t.Run(fmt.Sprintf("sqlite=%t", sqlite), func(t *testing.T) {
			r := newAnnotationRepo(t, sqlite, map[string]string{
				"First.java":  annotatedJava("First", "one"),
				"Second.java": annotatedJava("Second", "one"),
			})
			r.mi.GetIndexer("repo").config.MaxFileSize = 200
			r.saveSingle("First.java", annotatedJava("First", "one", "two", "three", "four", "five", "six", "seven", "eight"))
			delete(r.files, "First.java")
			r.requireFresh("owner skipped for its size")
		})
	}
}

type annotationReadCounter struct {
	graph.Store
	reads map[string]int
}

func (s *annotationReadCounter) GetNode(id string) *graph.Node {
	s.reads["GetNode"]++
	return s.Store.GetNode(id)
}

func (s *annotationReadCounter) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.reads["GetNodesByIDs"]++
	return s.Store.GetNodesByIDs(ids)
}

func (s *annotationReadCounter) GetFileNodes(path string) []*graph.Node {
	s.reads["GetFileNodes"]++
	return s.Store.GetFileNodes(path)
}

func (s *annotationReadCounter) GetInEdges(id string) []*graph.Edge {
	s.reads["GetInEdges"]++
	return s.Store.GetInEdges(id)
}

func (s *annotationReadCounter) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.reads["GetInEdgesByNodeIDs"]++
	return s.Store.GetInEdgesByNodeIDs(ids)
}

func (s *annotationReadCounter) GetOutEdges(id string) []*graph.Edge {
	s.reads["GetOutEdges"]++
	return s.Store.GetOutEdges(id)
}

func (s *annotationReadCounter) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.reads["GetOutEdgesByNodeIDs"]++
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

func TestSharedAnnotationAddsNoReadPerAnnotation(t *testing.T) {
	source := func(class string, count int) string {
		out := "package app;\n\nimport org.junit.jupiter.api.Test;\n\nclass " + class + " {\n"
		for i := range count {
			out += fmt.Sprintf("    @A%d\n    void m%d() {\n    }\n", i, i)
		}
		return out + "}\n"
	}
	for _, mode := range []string{"single", "batch", "delete single", "delete batch"} {
		t.Run(mode, func(t *testing.T) {
			reads := func(count int) map[string]int {
				r := newAnnotationRepo(t, false, map[string]string{
					"First.java":  source("First", count),
					"Second.java": source("Second", count),
				})
				counter := &annotationReadCounter{Store: r.store, reads: map[string]int{}}
				r.mi.GetIndexer("repo").graph = counter
				switch mode {
				case "single":
					r.saveSingle("First.java", "// note\n"+source("First", count))
				case "batch":
					r.saveBatch(map[string]string{"First.java": "// note\n" + source("First", count)})
				case "delete single":
					r.deleteSingle("First.java")
				case "delete batch":
					r.saveBatch(map[string]string{"First.java": ""})
				}
				require.Len(t, r.annotations(), map[bool]int{false: 5, true: 3}[strings.HasPrefix(mode, "delete")]*count)
				return counter.reads
			}
			one := reads(1)
			t.Log(one)
			require.NotEmpty(t, one)
			require.Equal(t, one, reads(20))
		})
	}
}
