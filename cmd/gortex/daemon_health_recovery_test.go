package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A repository whose interrupted first index exhausted automatic recovery is
// reported from the store's durable work record as recovery_stopped: degraded,
// not terminal, with the record's summary. A record still inside its
// recovery bound reports nothing.
func TestHealthMonitorReportsStoppedRecoveryFromWorkRecords(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{
		RepoPrefix: "big", Kind: graph.RepoWorkRetrack, Phase: graph.RetrackPhaseFirstIndex,
	}))

	m := newHealthMonitor(t.Context(), store, nil, zap.NewNop())
	m.diskUsage = func(string) (uint64, uint64, error) { return 100 * healthGiB, 50 * healthGiB, nil }
	assert.Equal(t, daemon.HealthStatusOK, m.Snapshot().Status, "recovery still in progress is not a reason")

	require.NoError(t, store.SetRepoWorkAttempts("big", graph.RepoWorkRetrack, graph.RepoWorkRecoveryLimit))
	snap := m.Snapshot()
	require.Equal(t, []string{daemon.HealthReasonRecoveryStopped}, reasonCodes(snap))
	assert.Equal(t, "big", snap.Reasons[0].Prefix)
	assert.Contains(t, snap.Reasons[0].Message, "automatic recovery stopped")
	assert.False(t, snap.Reasons[0].Terminal)
	assert.False(t, snap.Unavailable)
}
