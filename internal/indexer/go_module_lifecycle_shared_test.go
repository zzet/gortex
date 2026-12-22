package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

func goModuleLifecycleFixture(t *testing.T, backend string) (*MultiIndexer, graph.Store, []config.RepoEntry) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	caller, library, fork := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(caller, "go.mod"), "module example.org/caller\n")
	writeFile(t, filepath.Join(caller, "main.go"), "package caller\nimport library \"example.org/library\"\nfunc Caller() { library.Hello() }\n")
	for _, root := range []string{library, fork} {
		writeFile(t, filepath.Join(root, "go.mod"), "module example.org/library\n")
		writeFile(t, filepath.Join(root, "lib.go"), "package library\nfunc Hello() {}\n")
	}
	var g graph.Store = graph.New()
	if backend == "sqlite" {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		g = s
	}
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	return mi, g, []config.RepoEntry{{Path: caller, Name: "a", Workspace: "shared"}, {Path: library, Name: "b", Workspace: "shared"}, {Path: fork, Name: "fork", Workspace: "shared"}}
}

func goModuleLifecycleCall(t *testing.T, g graph.Store) *graph.Edge {
	t.Helper()
	var calls []*graph.Edge
	for _, e := range g.GetOutEdges("a/main.go::Caller") {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, e)
		}
	}
	require.Len(t, calls, 1, "the unchanged caller's call must survive provider eviction")
	return calls[0]
}
