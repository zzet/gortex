package store_sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestStartupOrphanClaimSurvivesDeferralAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "startup-orphan.sqlite")
	store, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	const prefix = "gone"
	nodes := make([]*graph.Node, basePurgeNodeChunkSize+2)
	for i := range nodes {
		name := fmt.Sprintf("Old%04d", i)
		nodes[i] = &graph.Node{
			ID: "gone/main.go::" + name, Name: name, Kind: graph.KindFunction,
			FilePath: "gone/main.go", RepoPrefix: prefix,
		}
	}
	require.NoError(t, store.AddBatchChecked(nodes, nil))
	require.NoError(t, store.ClaimStartupOrphan(t.Context(), prefix))
	require.True(t, store.StartupOrphanPending(prefix))

	store.bulkWindowOpen.Store(true)
	require.ErrorIs(t, store.AdvanceStartupOrphan(t.Context(), prefix, nil), ErrStartupOrphanDeferred)
	require.True(t, store.StartupOrphanPending(prefix))
	require.True(t, store.writeMu.TryLock(), "deferral retained the SQLite writer")
	store.writeMu.Unlock()
	store.bulkWindowOpen.Store(false)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deleted := 0
	err = store.DrainStartupOrphanBaseRowsContext(ctx, prefix, func(phase string, committed int) {
		if phase == "unreferenced_nodes" {
			deleted += committed
			cancel()
		}
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, deleted)
	require.Less(t, deleted, len(nodes))
	require.True(t, store.StartupOrphanPending(prefix), "chunk commit dropped the durable marker mirror")
	require.NoError(t, store.Close())

	reopened, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.True(t, reopened.StartupOrphanPending(prefix))
	require.Len(t, reopened.GetRepoNodes(prefix), len(nodes)-deleted)
	require.NoError(t, reopened.AdvanceStartupOrphan(t.Context(), prefix, nil))
	require.False(t, reopened.StartupOrphanPending(prefix))
	require.Empty(t, reopened.GetRepoNodes(prefix))
}

func TestStartupOrphanResumeAdvancesOverCapSidecarBatches(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"
	_, err := store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO file_mtimes (repo_prefix, file_path, mtime_ns)
	SELECT ?, 'file-' || i, i FROM seq`, purgeEdgeChunkRows+1, prefix)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	committed := 0
	require.NoError(t, store.AdvanceStartupOrphan(ctx, prefix, func(phase string, count int) {
		if phase == "sidecars" {
			require.Positive(t, count)
			require.LessOrEqual(t, count, basePurgeNodeChunkSize)
			committed += count
			require.True(t, store.StartupOrphanPending(prefix))
		}
	}))
	require.Greater(t, committed, basePurgeNodeChunkSize)
	require.False(t, store.StartupOrphanPending(prefix))
	require.Zero(t, countByPrefix(t, store.db, "file_mtimes", prefix))
}
