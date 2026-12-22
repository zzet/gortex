package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

func newPreEnrichSlugFixture(t *testing.T, stamped bool) (*MultiIndexer, *graph.Graph, *graph.Edge) {
	t.Helper()
	roots := map[string]string{
		"a": t.TempDir(),
		"b": t.TempDir(),
		"c": t.TempDir(),
	}
	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	global := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: roots["a"], Name: "a", Workspace: "shared"},
		{Path: roots["b"], Name: "b", Workspace: "shared"},
		{Path: roots["c"], Name: "c", Workspace: "shared"},
	}}
	global.SetConfigPath(globalPath)
	require.NoError(t, global.Save())
	configMgr, err := config.NewConfigManager(globalPath)
	require.NoError(t, err)

	workspaceID := ""
	if stamped {
		workspaceID = "shared"
	}
	base := graph.New()
	base.AddBatch([]*graph.Node{
		{ID: "a/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "a/a.go", Language: "go", RepoPrefix: "a", WorkspaceID: workspaceID},
		{ID: "a/a.go::Call", Kind: graph.KindFunction, Name: "Call", FilePath: "a/a.go", Language: "go", RepoPrefix: "a", WorkspaceID: workspaceID},
		{ID: "b/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "b/b.go", Language: "go", RepoPrefix: "b", WorkspaceID: workspaceID},
		{ID: "b/b.go::Serve", Kind: graph.KindFunction, Name: "Serve", FilePath: "b/b.go", Language: "go", RepoPrefix: "b", WorkspaceID: workspaceID},
		{ID: "c/c.go", Kind: graph.KindFile, Name: "c.go", FilePath: "c/c.go", Language: "go", RepoPrefix: "c", WorkspaceID: workspaceID},
		{ID: "c/c.go::Changed", Kind: graph.KindFunction, Name: "Changed", FilePath: "c/c.go", Language: "go", RepoPrefix: "c", WorkspaceID: workspaceID},
	}, nil)
	base.AddEdge(&graph.Edge{From: "a/a.go", To: "b/b.go", Kind: graph.EdgeImports, FilePath: "a/a.go", Line: 1})
	call := &graph.Edge{From: "a/a.go::Call", To: "unresolved::Serve", Kind: graph.EdgeCalls, FilePath: "a/a.go", Line: 3}
	base.AddEdge(call)
	store := base
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), configMgr, zap.NewNop())
	mi.repos = map[string]*RepoMetadata{
		"a": {RepoPrefix: "a", RootPath: roots["a"]},
		"b": {RepoPrefix: "b", RootPath: roots["b"]},
		"c": {RepoPrefix: "c", RootPath: roots["c"]},
	}
	if stamped {
		// AddBatch may materialize repository-owned builtins. Stamp the complete
		// fixture so this case represents a graph after its one-time migration.
		mi.BackfillWorkspaceSlugs()
	}
	return mi, store, call
}
