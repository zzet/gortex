package store_sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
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

func TestStartupOrphanPlaceholderFrontierSkipsForeignWindows(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"
	_, err := store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO edges (id, from_id, to_id, kind, file_path, line)
	SELECT i*3, 'live/a', 'live/b', 'calls', 'live/a.go', i FROM seq`, 2*basePurgeNodeChunkSize)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO edges (from_id, to_id, kind, file_path)
		VALUES ('gone/unresolved::x', 'live/b', 'arg_of', 'gone/a.go')`)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	cursor, n, done, err := store.advanceStartupOrphanPlaceholderChunk(ctx, prefix, startupOrphanFTSCursor{})
	require.NoError(t, err)
	require.Zero(t, n)
	require.False(t, done)
	require.EqualValues(t, 3*basePurgeNodeChunkSize, cursor.after.Int64)

	store.bulkWindowOpen.Store(true)
	next, n, done, err := store.advanceStartupOrphanPlaceholderChunk(ctx, prefix, cursor)
	store.bulkWindowOpen.Store(false)
	require.ErrorIs(t, err, ErrStartupOrphanDeferred)
	require.Equal(t, cursor, next)
	require.Zero(t, n)
	require.False(t, done)

	next, n, done, err = store.advanceStartupOrphanPlaceholderChunk(ctx, prefix, cursor)
	require.NoError(t, err)
	require.Zero(t, n)
	require.False(t, done)
	require.EqualValues(t, 6*basePurgeNodeChunkSize, next.after.Int64)
	_, n, done, err = store.advanceStartupOrphanPlaceholderChunk(ctx, prefix, next)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.True(t, done)
	require.True(t, store.StartupOrphanPending(prefix))
	var count int
	require.NoError(t, store.db.QueryRow("SELECT COUNT(*) FROM edges").Scan(&count))
	require.Equal(t, 2*basePurgeNodeChunkSize, count)
}

func TestStartupOrphanTerminalRejectsChangedDurableClaim(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	work, ok := store.repoWorkGet(prefix, graph.RepoWorkStartupOrphan)
	require.True(t, ok)
	resume := &StartupOrphanResume{
		started:   work.StartedAt,
		prefix:    prefix,
		graphDone: true,
		edgesDone: true,
		ftsPass:   2 * len(generationFTSDocidMaps),
		sidecar:   len(purgeSidecarTables),
	}
	_, err := store.writerDB.ExecContext(ctx, `UPDATE repo_work_outstanding
		SET started_at = started_at + 1 WHERE repo_prefix = ? AND kind = ?`, prefix, graph.RepoWorkStartupOrphan)
	require.NoError(t, err)
	require.ErrorContains(t, store.finishStartupOrphan(ctx, resume), "startup orphan claim changed")
	require.True(t, store.StartupOrphanPending(prefix))
	require.Equal(t, 1, countByPrefix(t, store.db, "repo_work_outstanding", prefix))
}

func TestStartupOrphanIncidentPlanUsesEndpointSeeks(t *testing.T) {
	store := openPurgeStore(t)
	for i, index := range []string{"edges_by_from", "edges_by_to"} {
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+startupOrphanIncidentDeletes[i], "gone", basePurgeNodeChunkSize, 7, purgeEdgeChunkRows)
		require.NoError(t, err)
		var endpointSeek, targetSeek bool
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			endpointSeek = endpointSeek || strings.Contains(detail, "SEARCH e USING COVERING INDEX "+index+" (view_gen=? AND ")
			targetSeek = targetSeek || strings.Contains(detail, "SEARCH nodes USING COVERING INDEX nodes_by_repo_kind (repo_prefix=?)")
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.True(t, endpointSeek, "missing two-column seek on %s", index)
		require.True(t, targetSeek, "missing exact-prefix covering seek")
	}
}

func TestStartupOrphanGraphFrontierSurvivesSparseHigherGenerationDeferral(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"
	_, err := store.writerDB.ExecContext(ctx, `INSERT INTO nodes (id, view_gen, kind, name, file_path, repo_prefix)
		VALUES ('gone/a', 4096, 'function', 'A', 'gone/a.go', 'gone')`)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < 64
	) INSERT INTO edges (from_id, to_id, kind, view_gen)
	SELECT 'live/a', 'live/b', 'calls', i FROM seq`)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO edges (from_id, to_id, kind, view_gen)
		VALUES ('live/a', 'gone/a', 'calls', 4096)`)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	work, ok := store.repoWorkGet(prefix, graph.RepoWorkStartupOrphan)
	require.True(t, ok)
	resume := &StartupOrphanResume{prefix: prefix, started: work.StartedAt}
	for i := 1; i <= 3; i++ {
		_, n, done, err := store.advanceStartupOrphanGraphBatch(ctx, prefix, resume)
		require.NoError(t, err)
		require.Zero(t, n)
		require.False(t, done)
		require.EqualValues(t, i, resume.graphGeneration.Int64)
	}
	store.bulkWindowOpen.Store(true)
	_, _, _, err = store.advanceStartupOrphanGraphBatch(ctx, prefix, resume)
	store.bulkWindowOpen.Store(false)
	require.ErrorIs(t, err, ErrStartupOrphanDeferred)
	require.EqualValues(t, 3, resume.graphGeneration.Int64)
	// A foreground graph commit invalidates the empty earlier-generation
	// observations. A new incident edge in generation one must survive until
	// the next census sees it, even though the cursor had passed that view.
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO edges (from_id, to_id, kind, view_gen)
		VALUES ('live/a', 'gone/a', 'calls', 1)`)
	require.NoError(t, err)
	store.edgeMutationRevision.Add(1)
	require.NoError(t, store.ResumeStartupOrphan(ctx, prefix, resume, nil))
	var count int
	require.NoError(t, store.db.QueryRow("SELECT COUNT(*) FROM edges").Scan(&count))
	require.Equal(t, 64, count)
	require.False(t, store.StartupOrphanPending(prefix))
}
