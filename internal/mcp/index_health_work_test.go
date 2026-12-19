//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// index_health reports work outstanding for every configured repository,
// including one that is not loaded: past the recovery bound the startup
// refuses its track, and its "recovery stopped" record is the line that says
// why. The field is stamped outside the cached payload, so it goes on the
// next call once the record clears.
func TestIndexHealthWorkOutstanding(t *testing.T) {
	srv, _ := setupTestServer(t)
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	srv.graph = store

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: t.TempDir(), Name: "stopped"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	srv.configManager = cm

	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "stopped", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace}))
	require.NoError(t, store.SetRepoWorkAttempts("stopped", graph.RepoWorkRetrack, graph.RepoWorkRecoveryLimit))
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "untracked", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace}))

	payload := srv.refreshIndexHealthFileFailures(context.Background(), map[string]any{})
	work, ok := payload["work_outstanding"].([]daemon.WorkOutstandingStatus)
	require.True(t, ok, "index_health did not report the outstanding record")
	require.Len(t, work, 1, "only configured or loaded repositories are reported")
	assert.Equal(t, "stopped", work[0].Prefix)
	assert.True(t, work[0].RecoveryStopped)
	assert.Contains(t, work[0].Summary, "index_repository")

	require.NoError(t, store.EndRepoWork("stopped", graph.RepoWorkRetrack))
	payload = srv.refreshIndexHealthFileFailures(context.Background(), payload)
	assert.NotContains(t, payload, "work_outstanding", "a cleared record was still reported")
}
