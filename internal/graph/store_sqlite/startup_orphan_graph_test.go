package store_sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartupOrphanGraphResidueResumesAfterCommittedEdgeBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph-orphan.sqlite")
	store, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	const prefix = "gone"
	ctx := t.Context()
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO nodes (id, view_gen, kind, name, file_path, repo_prefix)
		VALUES ('gone/a', 7, 'function', 'A', 'gone/a.go', 'gone'),
		       ('gone/a', 9, 'function', 'A', 'gone/a.go', 'gone'),
		       ('live/a', 7, 'function', 'Live', 'live/a.go', 'live')`)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO edges (from_id, to_id, kind, view_gen, line)
	SELECT 'live/a', 'gone/a', 'calls', 7 + i % 2, i FROM seq`, purgeEdgeChunkRows+1)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO edges (from_id, to_id, kind, view_gen, file_path)
		VALUES ('gone/a', 'live/a', 'calls', 9, 'gone/a.go'),
		       ('gone/unresolved::x', 'live/a', 'arg_of', 9, 'gone/a.go'),
		       ('gone/nested/unresolved::x', 'live/a', 'arg_of', 9, 'gone/nested/a.go'),
		       ('live/a', 'live/b', 'calls', 7, 'live/a.go')`)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))

	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	committedEdges := 0
	err = store.AdvanceStartupOrphan(canceled, prefix, func(phase string, n int) {
		require.True(t, store.StartupOrphanPending(prefix))
		if phase == "incident_edges" {
			require.Positive(t, n)
			require.LessOrEqual(t, n, purgeEdgeChunkRows)
			committedEdges += n
			cancel()
		}
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, committedEdges)
	require.Equal(t, 2, countByPrefix(t, store.db, "nodes", prefix))
	require.NoError(t, store.Close())

	reopened, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.True(t, reopened.StartupOrphanPending(prefix))
	require.NoError(t, reopened.AdvanceStartupOrphan(ctx, prefix, nil))
	require.False(t, reopened.StartupOrphanPending(prefix))
	require.Zero(t, countByPrefix(t, reopened.db, "nodes", prefix))
	require.Equal(t, 1, countByPrefix(t, reopened.db, "nodes", "live"))
	var edges, retained int
	require.NoError(t, reopened.db.QueryRow("SELECT COUNT(*) FROM edges").Scan(&edges))
	require.NoError(t, reopened.db.QueryRow(`SELECT COUNT(*) FROM edges
		WHERE from_id = 'gone/nested/unresolved::x' OR (from_id = 'live/a' AND to_id = 'live/b')`).Scan(&retained))
	require.Equal(t, 2, retained)
	require.Equal(t, retained, edges)
}

func TestStartupOrphanGraphResidueDeletesMultipleNonBaseNodeBatches(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"
	const total = 2*basePurgeNodeChunkSize + 1
	_, err := store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO nodes (id, view_gen, kind, name, file_path, repo_prefix)
	SELECT 'gone/' || i, 9, 'function', 'A', 'gone/a.go', 'gone' FROM seq`, total)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	var batches []int
	require.NoError(t, store.AdvanceStartupOrphan(ctx, prefix, func(phase string, n int) {
		if phase == "residual_nodes" {
			require.True(t, store.StartupOrphanPending(prefix))
			batches = append(batches, n)
		}
	}))
	require.Equal(t, []int{basePurgeNodeChunkSize, basePurgeNodeChunkSize, 1}, batches)
	require.Zero(t, countByPrefix(t, store.db, "nodes", prefix))
	require.False(t, store.StartupOrphanPending(prefix))
}
