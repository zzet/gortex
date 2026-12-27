package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestZeroProgressNamesOldestReader(t *testing.T) {
	s, ckpt := finalBackfillFixture(t)
	s.db.SetMaxOpenConns(2)
	logs := captureReclaimLog(t)
	shortenWALReclaimLaneReaderWait(t, 100*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	const olderSQL = `SELECT length(payload) FROM wal_churn WHERE id = 1`
	const youngerSQL = `SELECT length(payload) FROM wal_churn WHERE id IN (1)`
	older, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = older.Rollback() }()
	var length int
	require.NoError(t, older.QueryRowContext(ctx, olderSQL).Scan(&length))
	require.Equal(t, len("before"), length)

	// The older snapshot predates the new WAL frames. The younger reader
	// is still genuinely admitted, with a different statement and snapshot.
	require.NoError(t, churnWriteOnce(s, 1))
	younger, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = younger.Rollback() }()
	var youngerLength int
	require.NoError(t, younger.QueryRowContext(ctx, youngerSQL).Scan(&youngerLength))
	require.Equal(t, 1024, youngerLength, "the competing reader must see the committed WAL tail")
	olderConn := activeWALReaderByStatement(t, s.readGate, olderSQL)
	youngerConn := activeWALReaderByStatement(t, s.readGate, youngerSQL)
	require.LessOrEqual(t, olderConn.since.Load(), youngerConn.since.Load())
	require.NoError(t, older.QueryRowContext(ctx, olderSQL).Scan(&length))
	require.Equal(t, len("before"), length, "the pinned reader must retain its snapshot")

	complete, retry := runPassiveCounterFixture(s, ckpt)
	require.False(t, complete)
	require.True(t, retry)
	first := s.WALPassiveStats()
	require.EqualValues(t, 1, first.Attempts)
	require.EqualValues(t, 1, first.Incomplete)
	require.Zero(t, first.FramesUnobserved)
	require.Zero(t, first.ZeroProgress)
	require.Positive(t, first.FramesBackfilledTotal)

	wal := s.dbPath + "-wal"
	size := walFileSize(wal)
	require.Greater(t, size, int64(2))
	require.Less(t, size, int64(16<<20), "fixture WAL stays small")
	cfg := walReclaimConfig{
		thresholdBytes: size - 1,
		drainDeadline:  150 * time.Millisecond,
		truncateBudget: walReclaimTruncateBudget,
		readerWait:     100 * time.Millisecond,
	}
	var waited, writerFree bool
	previous := walReclaimRoundObserver
	walReclaimRoundObserver = func(stage string, epoch uint64, older int, err error) {
		if !waited && (stage == "full_wait_start" || stage == "partial_wait_start") {
			waited = older > 0
			writerFree = s.writeMu.TryLock()
			if writerFree {
				s.writeMu.Unlock()
			}
		}
		if previous != nil {
			previous(stage, epoch, older, err)
		}
	}
	defer func() { walReclaimRoundObserver = previous }()
	ordinaryLogStart := len(logs.String())
	ordinary := s.reclaimWALOnce(cfg, ckpt, wal)
	logWALReclaimOutcome(ordinary, time.Second, &walReclaimSkipLog{}, time.Now())
	require.True(t, waited && writerFree, "ordinary wait must have a reader cohort and leave the writer gate free")
	require.Equal(t, walReclaimDeferred, ordinary.outcome, "reason=%s", ordinary.reason)
	require.False(t, ordinary.urgent)
	require.True(t, ordinary.hasBlocker)
	require.Equal(t, olderSQL, ordinary.blocker.Label)
	require.Less(t, ordinary.blocker.Age, 10*time.Second)
	ordinaryLog := logs.String()[ordinaryLogStart:]
	require.NotContains(t, ordinaryLog, "WARN", "reclaim should not warn below the warning age")
	require.Contains(t, ordinaryLog, fmt.Sprintf("statement=%q", olderSQL), "the deferral line names the reader at any age")
	require.NotContains(t, ordinaryLog, fmt.Sprintf("statement=%q", youngerSQL))

	// Only age the exact admitted connection for the reporting boundary.
	// No fake checkpoint result, reader cohort, or WAL contents are involved.
	actualSince := olderConn.since.Load()
	olderConn.since.Store(time.Now().Add(-10 * time.Second).UnixNano())
	func() {
		defer olderConn.since.Store(actualSince)
		passiveLogStart := len(logs.String())
		complete, retry := runPassiveCounterFixture(s, ckpt)
		require.False(t, complete)
		require.True(t, retry)
		second := s.WALPassiveStats()
		require.EqualValues(t, 2, second.Attempts)
		require.EqualValues(t, 2, second.Incomplete)
		require.Zero(t, second.FramesUnobserved)
		require.EqualValues(t, 1, second.ZeroProgress)
		require.Equal(t, "zero_progress", second.LastOutcome)
		require.Equal(t, first.FramesBackfilledTotal, second.FramesBackfilledTotal)
		passiveLog := logs.String()[passiveLogStart:]
		assert.True(t, slices.ContainsFunc(strings.Split(passiveLog, "\n"), func(line string) bool {
			return strings.Contains(line, "mode=PASSIVE") && strings.Contains(line, fmt.Sprintf("statement=%q", olderSQL))
		}), "zero-progress PASSIVE did not name the exact oldest statement: %s", passiveLog)
		assert.NotContains(t, passiveLog, fmt.Sprintf("statement=%q", youngerSQL))
		assert.Regexp(t, `outcome=zero_progress wal_frames=[1-9]\d* backfilled=\d+ oldest_gated_reader_age=`, passiveLog)

		reclaimLogStart := len(logs.String())
		blocked := s.reclaimWALOnce(cfg, ckpt, wal)
		logWALReclaimOutcome(blocked, time.Second, &walReclaimSkipLog{}, time.Now())
		require.Equal(t, walReclaimDeferred, blocked.outcome, "reason=%s", blocked.reason)
		require.False(t, blocked.urgent)
		require.Greater(t, blocked.bytesBefore, cfg.thresholdBytes)
		require.True(t, blocked.hasBlocker)
		require.Equal(t, olderSQL, blocked.blocker.Label)
		require.GreaterOrEqual(t, blocked.blocker.Age, 10*time.Second)
		require.Less(t, blocked.blocker.Age, time.Minute)
		reclaimLog := logs.String()[reclaimLogStart:]
		assert.Contains(t, reclaimLog, fmt.Sprintf("statement=%q", olderSQL), "above-threshold reclaim did not name the 10-second holder")
		assert.NotContains(t, reclaimLog, fmt.Sprintf("statement=%q", youngerSQL))
	}()

	require.NoError(t, older.Rollback())
	require.NoError(t, younger.Rollback())
	after := s.reclaimWALOnce(cfg, ckpt, wal)
	require.Equal(t, walReclaimReset, after.outcome, "reason=%s", after.reason)
	require.False(t, after.hasBlocker)
	require.True(t, walLogIsReset(s.dbPath, wal))
}

func activeWALReaderByStatement(t *testing.T, gate *sqliteReadGate, statement string) *gatedConn {
	t.Helper()
	require.NotNil(t, gate)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	var found *gatedConn
	for c := range gate.conns {
		if c.label.Load() == statement {
			require.Nil(t, found, "duplicate active connection for %q", statement)
			found = c
		}
	}
	require.NotNil(t, found, "no active gated connection for %q", statement)
	return found
}
