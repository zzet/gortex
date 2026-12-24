//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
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

// A Razor component calls another one without an import, so the main resolver
// can't confirm a call into another folder. It has its link after a start and
// after a save if only one component declares the method.
func TestSaveKeepsRazorCallsAcrossFolders(t *testing.T) {
	root := t.TempDir()
	page := filepath.Join(root, "ui", "Page.razor")
	text := "@code {\n    private Grid grid;\n    private Chart chart;\n\n    private void Use()\n    {\n        grid.Refresh();\n        chart.Reset();\n    }\n}\n"
	writeFileMk(t, page, text)
	writeFileMk(t, filepath.Join(root, "parts", "Grid.razor"), "@code {\n    public void Refresh() {}\n\n    public void Reset() {}\n}\n")
	writeFileMk(t, filepath.Join(root, "charts", "Chart.razor"), "@code {\n    public void Reset() {}\n}\n")
	mi, store := ambiguousCallIndexer(t, config.RepoEntry{Name: "repo", Path: root})
	check := func(t *testing.T) {
		t.Helper()
		got := make(map[int]string)
		for _, e := range store.AllEdges() {
			if e.Kind == graph.EdgeCalls && e.FilePath == "repo/ui/Page.razor" {
				got[e.Line] = e.To
			}
		}
		require.Contains(t, got, 7)
		require.True(t, strings.HasPrefix(got[7], "repo/parts/Grid.razor"), "bound to %s", got[7])
		require.Contains(t, got, 8)
		require.True(t, graph.IsUnresolvedTarget(got[8]), "bound to %s", got[8])
	}
	t.Run("start", func(t *testing.T) {
		require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
		check(t)
	})
	t.Run("save", func(t *testing.T) {
		writeFile(t, page, text+"\n<p>More</p>\n")
		_, err := mi.IncrementalReindexRepo("repo", []string{page})
		require.NoError(t, err)
		check(t)
	})
}
