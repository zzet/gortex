package store_sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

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

func TestStartupOrphanSidecarFrontierCrossesForeignWindows(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"
	_, err := store.writerDB.ExecContext(ctx, `CREATE TABLE orphan_cursor_test (
		id INTEGER NOT NULL, sub INTEGER NOT NULL, repo_prefix TEXT NOT NULL,
		PRIMARY KEY (id, sub)
	) WITHOUT ROWID`)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO orphan_cursor_test SELECT i, 1, 'live' FROM seq`, 2*basePurgeNodeChunkSize)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO orphan_cursor_test VALUES (99999, 2, 'gone')`)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	cursor, n, done, err := store.advanceStartupOrphanSidecar(ctx, prefix, "orphan_cursor_test", startupOrphanSidecarCursor{})
	require.NoError(t, err)
	require.Zero(t, n)
	require.False(t, done)
	require.EqualValues(t, basePurgeNodeChunkSize, cursor.after[0])
	store.bulkWindowOpen.Store(true)
	next, n, done, err := store.advanceStartupOrphanSidecar(ctx, prefix, "orphan_cursor_test", cursor)
	store.bulkWindowOpen.Store(false)
	require.ErrorIs(t, err, ErrStartupOrphanDeferred)
	require.Equal(t, cursor, next)
	require.Zero(t, n)
	require.False(t, done)
	next, n, done, err = store.advanceStartupOrphanSidecar(ctx, prefix, "orphan_cursor_test", cursor)
	require.NoError(t, err)
	require.Zero(t, n)
	require.False(t, done)
	require.EqualValues(t, 2*basePurgeNodeChunkSize, next.after[0])
	_, n, done, err = store.advanceStartupOrphanSidecar(ctx, prefix, "orphan_cursor_test", next)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.True(t, done)
	require.Equal(t, 2*basePurgeNodeChunkSize, countByPrefix(t, store.db, "orphan_cursor_test", "live"))
	require.True(t, store.StartupOrphanPending(prefix))
}

func TestStartupOrphanReopensAfterCommittedGraphAndFTSProgress(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "mixed-orphan.sqlite")
	store, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	const prefix = "gone"
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO nodes (id, view_gen, kind, name, file_path, repo_prefix)
		VALUES ('gone/a', 7, 'function', 'A', 'gone/a.go', 'gone')`)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO symbol_fts (rowid, node_id, repo_prefix, tokens)
	SELECT i*3, 'target-' || i, ?, 'target' FROM seq`, basePurgeNodeChunkSize+1, prefix)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	step, cancel := context.WithCancel(ctx)
	defer cancel()
	var nodes, fts int
	err = store.AdvanceStartupOrphan(step, prefix, func(phase string, n int) {
		switch phase {
		case "residual_nodes":
			nodes += n
		case "fts":
			fts += n
			cancel()
		}
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, nodes)
	require.Equal(t, basePurgeNodeChunkSize, fts)
	require.NoError(t, store.Close())

	reopened, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.True(t, reopened.StartupOrphanPending(prefix))
	require.Zero(t, countByPrefix(t, reopened.db, "nodes", prefix))
	require.Equal(t, 1, countByPrefix(t, reopened.db, "symbol_fts", prefix))
	require.NoError(t, reopened.AdvanceStartupOrphan(ctx, prefix, nil))
	require.Zero(t, countByPrefix(t, reopened.db, "symbol_fts", prefix))
	require.False(t, reopened.StartupOrphanPending(prefix))
}

func TestStartupOrphanWaitsForWALHeadroomOutsideWriter(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	store := openPurgeStore(t)
	store.stopCheckpointLoop()
	ctx := t.Context()
	const prefix = "gone"
	store.AddNode(&graph.Node{ID: "gone/a", Kind: graph.KindFunction, Name: "A", FilePath: "gone/a.go", RepoPrefix: prefix})
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	require.Positive(t, store.retirementLogBytes(), "fixture must have a real WAL frame")
	store.walReclaim.mu.Lock()
	store.walReclaim.stats.ThresholdBytes = 1
	store.walReclaim.stats.CeilingBytes = 1
	store.walReclaim.mu.Unlock()

	step, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var result error
	before := store.WALReclaimStats().RetirementWaits
	go func() {
		defer close(done)
		result = store.AdvanceStartupOrphan(step, prefix, nil)
	}()
	defer func() {
		cancel()
		<-done
	}()
	require.Eventually(t, func() bool {
		return store.WALReclaimStats().RetirementWaits > before
	}, 2*time.Second, time.Millisecond, "generic cleanup never reached the retirement WAL wait")
	require.True(t, store.writeMu.TryLock(), "WAL headroom wait must leave the SQLite writer available")
	store.writeMu.Unlock()
	require.NotNil(t, store.GetNode("gone/a"))
	require.True(t, store.StartupOrphanPending(prefix))
	cancel()
	<-done
	require.ErrorIs(t, result, context.Canceled)
	require.NotNil(t, store.GetNode("gone/a"))
	require.True(t, store.StartupOrphanPending(prefix))
}
