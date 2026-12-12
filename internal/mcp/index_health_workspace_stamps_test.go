package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// healthServerSharingRepoGraph wires a server the way the daemon does: one
// graph shared by every tracked repo, a root indexer over it (whose detected
// total falls back to the graph's file count, so it covers every repo), and
// the MultiIndexer that tracks the repos.
func healthServerSharingRepoGraph(t *testing.T, named map[string]string) *Server {
	t.Helper()
	srv, _ := setupTestServer(t)
	entries := make([]config.RepoEntry, 0, len(named))
	for name, path := range named {
		entries = append(entries, config.RepoEntry{Path: path, Name: name})
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: entries}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(context.Background(), entry)
		require.NoError(t, err)
	}
	srv.graph = g
	srv.indexer = indexer.New(g, reg, config.IndexConfig{}, zap.NewNop())
	srv.configManager = cm
	srv.multiIndexer = mi
	return srv
}

// Issue #1769: two repos moved into a shared workspace lost most of their
// files from file and symbol lookup while index health said health_score 100
// and index_complete true. Their nodes still carried the old workspace stamp;
// every count was intact, so nothing in health could see it. Health must name
// such a repo until its re-stamp lands, score it by the share of files
// lookups still find, and go back to its clean values after.
func TestIndexHealthReportsWorkspaceRestamp(t *testing.T) {
	moved := writeRepo(t, map[string]string{
		"api/items.go": "package api\n\nfunc RenameItem() {}\n",
		"api/users.go": "package api\n\nfunc RenameUser() {}\n",
	})
	stays := writeRepo(t, map[string]string{
		"a.go": "package b\n\nfunc A() {}\n",
		"b.go": "package b\n\nfunc B() {}\n",
		"c.go": "package b\n\nfunc C() {}\n",
	})
	srv := healthServerSharingRepoGraph(t, map[string]string{"alpha": moved, "beta": stays})

	clean := srv.buildIndexHealthPayload()
	require.NotNil(t, clean)
	require.NotContains(t, clean, "workspace_stamps", "freshly tracked repos are stamped with their grant")
	require.Equal(t, 5, clean["total_detected"], "fixture: the detected total covers both repos' files")
	require.Equal(t, 100.0, clean["health_score"], "fixture: a clean index scores 100")

	// `gortex workspace set <repo> shared` writes the repo's .gortex.yaml, and
	// the daemon loads it (the first step of a reload) but has not started the
	// re-stamp yet.
	require.NoError(t, os.WriteFile(filepath.Join(moved, ".gortex.yaml"), []byte("workspace: shared\nproject: shared\n"), 0o644))
	srv.configManager.LoadWorkspaceConfig("alpha", moved)

	stale := srv.buildIndexHealthPayload()
	require.NotNil(t, stale)
	rows, ok := stale["workspace_stamps"].([]map[string]any)
	require.True(t, ok, "health must list the repo whose stamps are out of date: %v", stale["workspace_stamps"])
	require.Len(t, rows, 1)
	assert.Equal(t, "alpha", rows[0]["repo"])
	assert.Equal(t, "pending", rows[0]["state"])
	assert.Equal(t, "shared", rows[0]["workspace"])
	assert.Equal(t, 2, rows[0]["files"])
	assert.Equal(t, false, stale["index_complete"])
	assert.Equal(t, clean["status"], stale["status"], "status is unchanged by out-of-date stamps")
	// Lookups still find beta's 3 of the 5 files.
	assert.Equal(t, 60.0, stale["health_score"], "health_score is the share of files lookups still find")
	rec, _ := stale["recommendation"].(string)
	assert.Contains(t, rec, "alpha")
	assert.Contains(t, rec, "gortex daemon reload")

	// `gortex daemon reload` starts the re-stamp, which runs in the background.
	srv.multiIndexer.RefreshRepoConfigs()
	deadline := time.Now().Add(30 * time.Second)
	for len(srv.multiIndexer.WorkspaceStamps()) != 0 {
		require.False(t, time.Now().After(deadline), "the re-stamp did not finish")
		time.Sleep(20 * time.Millisecond)
	}

	after := srv.buildIndexHealthPayload()
	require.NotNil(t, after)
	assert.NotContains(t, after, "workspace_stamps")
	assert.Equal(t, clean["index_complete"], after["index_complete"])
	assert.Equal(t, clean["health_score"], after["health_score"])
}
