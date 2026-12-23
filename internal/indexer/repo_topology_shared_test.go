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
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/search"
)

// repoTopologyFixture tracks Go repositories in one SQLite store with no edge
// between any two: "lib" (module example.org/library), "app", and one module
// per extra name, each with a lib.go like lib's.
func repoTopologyFixture(t *testing.T, extra ...string) (*MultiIndexer, graph.Store, map[string]string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	lib, app := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(lib, "go.mod"), "module example.org/library\n")
	writeFile(t, filepath.Join(lib, "lib.go"), "package library\nfunc Hello() {}\nfunc Local() { Hello() }\n")
	writeFile(t, filepath.Join(app, "go.mod"), "module example.org/app\n")
	writeFile(t, filepath.Join(app, "main.go"), "package app\nfunc Run() {}\nfunc Start() { Run() }\n")
	roots := map[string]string{"lib": lib, "app": app}
	entries := []config.RepoEntry{
		{Path: lib, Name: "lib", Workspace: "shared"},
		{Path: app, Name: "app", Workspace: "shared"},
	}
	for _, name := range extra {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "go.mod"), "module example.org/"+name+"\n")
		writeFile(t, filepath.Join(root, "lib.go"), "package "+name+"\nfunc Hello() {}\nfunc Local() { Hello() }\n")
		roots[name] = root
		entries = append(entries, config.RepoEntry{Path: root, Name: name, Workspace: "shared"})
	}

	s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	mi := NewMultiIndexer(s, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	// Drain background frontier reads before the indexer and store close.
	t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })
	for _, entry := range entries {
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
	}
	return mi, s, roots
}

func reachIDs(entries []reach.Entry) []string {
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	return ids
}
