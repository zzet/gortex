package store_sqlite

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartupOrphanFTSAdvancesSparseWindowsAndResumes(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"

	// The first full symbol window has foreign documents only, at signed and
	// widely spaced docids. The target starts beyond that physical window.
	_, err := store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO symbol_fts (rowid, node_id, repo_prefix, tokens)
	SELECT -9000000 + i*1000, 'foreign-' || i, 'Gone', 'foreign' FROM seq`, basePurgeNodeChunkSize)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?
	) INSERT INTO symbol_fts (rowid, node_id, repo_prefix, tokens)
	SELECT i*1000, 'target-' || i, ?, 'target' FROM seq`, basePurgeNodeChunkSize+2, prefix)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO symbol_fts_rowid (view_gen, node_id, repo_prefix, fts_rowid)
	SELECT 1, node_id, repo_prefix, rowid FROM symbol_fts WHERE repo_prefix = ? AND rowid < ?`,
		prefix, (basePurgeNodeChunkSize+2)*1000)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO content_fts (rowid, node_id, repo_prefix, file_path, ordinal, body)
	VALUES (-7, 'mapped-target', 'gone', 'p.go', 0, 'target'),
	       (0, 'legacy-target', 'gone', 'p.go', 1, 'target'),
	       (19, 'foreign', 'gone-child', 'p.go', 0, 'foreign'),
	       (27, 'shared', '', 'p.go', 0, 'shared')`)
	require.NoError(t, err)
	_, err = store.writerDB.ExecContext(ctx, `INSERT INTO content_fts_rowid (view_gen, fts_rowid, repo_prefix, file_path)
	VALUES (1, -7, 'gone', 'p.go'), (1, 19, 'gone-child', 'p.go'), (1, 27, '', 'p.go'),
	       (1, 37, 'gone', 'missing.go')`)
	require.NoError(t, err)

	require.Error(t, store.advanceStartupOrphanFTS(ctx, prefix, nil))
	require.Equal(t, basePurgeNodeChunkSize+2, countByPrefix(t, store.db, "symbol_fts", prefix))
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))

	window, removed, done, err := store.advanceStartupOrphanFTSChunk(ctx, prefix, generationFTSDocidMaps[0], false, startupOrphanFTSCursor{})
	require.NoError(t, err)
	require.Zero(t, removed, "the first 900 physical rows are unrelated")
	require.False(t, done, "an empty matching window is not completion")
	require.True(t, window.after.Valid)
	require.EqualValues(t, -9000000+basePurgeNodeChunkSize*1000, window.after.Int64)

	interrupt, cancel := context.WithCancel(ctx)
	defer cancel()
	deleted := 0
	report := func(phase string, n int) {
		require.Equal(t, "fts", phase)
		require.Positive(t, n)
		require.LessOrEqual(t, n, 2*basePurgeNodeChunkSize)
		require.True(t, store.StartupOrphanPending(prefix))
		require.True(t, store.writeMu.TryLock(), "committed progress must not hold the writer")
		store.writeMu.Unlock()
		deleted += n
	}
	require.ErrorIs(t, store.advanceStartupOrphanFTS(interrupt, prefix, func(phase string, n int) {
		report(phase, n)
		cancel()
	}), context.Canceled)
	require.Equal(t, 2*basePurgeNodeChunkSize, deleted)
	require.Equal(t, 2, countByPrefix(t, store.db, "symbol_fts", prefix))
	require.NoError(t, store.advanceStartupOrphanFTS(ctx, prefix, report))
	require.Equal(t, 2*basePurgeNodeChunkSize+7, deleted)
	require.True(t, store.StartupOrphanPending(prefix), "only the terminal sweep clears the marker")
	for _, docids := range generationFTSDocidMaps {
		require.Zero(t, countByPrefix(t, store.db, docids.fts, prefix))
		require.Zero(t, countByPrefix(t, store.db, docids.ids, prefix))
	}
	require.Equal(t, basePurgeNodeChunkSize, countByPrefix(t, store.db, "symbol_fts", "Gone"))
	for _, table := range []string{"content_fts", "content_fts_rowid"} {
		require.Equal(t, 1, countByPrefix(t, store.db, table, "gone-child"))
		require.Equal(t, 1, countByPrefix(t, store.db, table, ""))
	}
}

func TestStartupOrphanFTSRefusesMismatchedDocidOwnership(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("mapped_%t", mapped), func(t *testing.T) {
			store := openPurgeStore(t)
			ctx := t.Context()
			const prefix = "gone"
			docRepo, mapRepo := prefix, "foreign"
			if mapped {
				docRepo, mapRepo = mapRepo, docRepo
			}
			_, err := store.writerDB.ExecContext(ctx, `INSERT INTO symbol_fts (rowid, node_id, repo_prefix, tokens)
				VALUES (9, 'example', ?, 'example')`, docRepo)
			require.NoError(t, err)
			_, err = store.writerDB.ExecContext(ctx, `INSERT INTO symbol_fts_rowid (view_gen, node_id, repo_prefix, fts_rowid)
				VALUES (1, 'example', ?, 9)`, mapRepo)
			require.NoError(t, err)
			require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
			require.ErrorContains(t, store.advanceStartupOrphanFTS(ctx, prefix, func(string, int) {
				t.Fatal("an ownership conflict reported a deletion")
			}), "docid ownership conflict")
			require.True(t, store.StartupOrphanPending(prefix))
			require.Equal(t, 1, countByPrefix(t, store.db, "symbol_fts", docRepo))
			require.Equal(t, 1, countByPrefix(t, store.db, "symbol_fts_rowid", mapRepo))
		})
	}
}

func TestStartupOrphanFTSRequiresDurableClaim(t *testing.T) {
	store := openPurgeStore(t)
	ctx := t.Context()
	const prefix = "gone"
	_, err := store.writerDB.ExecContext(ctx, `INSERT INTO symbol_fts (rowid, node_id, repo_prefix, tokens)
		VALUES (11, 'target', ?, 'target')`, prefix)
	require.NoError(t, err)
	require.NoError(t, store.ClaimStartupOrphan(ctx, prefix))
	_, err = store.writerDB.ExecContext(ctx, `DELETE FROM repo_work_outstanding WHERE repo_prefix = ?`, prefix)
	require.NoError(t, err)
	require.True(t, store.StartupOrphanPending(prefix), "the test leaves the process mirror populated")
	require.ErrorContains(t, store.advanceStartupOrphanFTS(ctx, prefix, nil), "durable startup orphan claim disappeared")
	require.Equal(t, 1, countByPrefix(t, store.db, "symbol_fts", prefix))
}
