package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// pinWithRead opens a read after the log has frames, so that it holds a read
// mark in the log and refuses every reset until it ends.
func pinWithRead(t *testing.T, s *Store, query string) {
	t.Helper()
	require.NoError(t, churnWriteOnce(s, 1))
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var n int
	require.NoError(t, tx.QueryRow(query).Scan(&n))
}

// Every refusal by a reader names the read on its own line, and the name
// decides nothing: hasBlocker would also release the parked writers.
func TestReclaimRefusalNamesTheReader(t *testing.T) {
	const query = `SELECT count(*) FROM wal_churn WHERE id = 1`
	requireNamed := func(t *testing.T, res walReclaimResult, reason string) {
		t.Helper()
		require.Contains(t, res.reason, reason)
		require.False(t, res.hasBlocker, "the refusal must keep its old effect on parked writers")
		logs := captureReclaimLog(t)
		res.outcome = walReclaimDeferred
		logWALReclaimOutcome(res, time.Second, &walReclaimSkipLog{}, time.Now())
		require.Regexp(t, `wal reclaim deferred reason="`+reason+`.* oldest_gated_reader_age=\S+ admitted_epoch=\d+ statement="SELECT count\(\*\) FROM wal_churn WHERE id = 1"`, logs.String())

		// A later stage that gives up for another reason does not blame the reader.
		logs = captureReclaimLog(t)
		res.reason = "writer_gate"
		logWALReclaimOutcome(res, time.Second, &walReclaimSkipLog{}, time.Now())
		require.Contains(t, logs.String(), `reason="writer_gate"`)
		require.NotContains(t, logs.String(), "statement=")
	}
	attempt := func(t *testing.T) *walReclaimResult {
		return &walReclaimResult{pressure: true, attempt: &backgroundCheckpointAttempt{ctx: t.Context(), copy: &walCopyAttempt{}}}
	}

	t.Run("rounds end at the deadline", func(t *testing.T) {
		shortenWALReclaimLaneReaderWait(t, 0)
		s, ckpt := finalBackfillFixture(t)
		pinWithRead(t, s, query)
		res := &walReclaimResult{}
		require.ErrorIs(t, s.reclaimWALInLaneOpenGate(t.Context(), walReclaimConfig{}, ckpt, res), errWALReclaimReadersInFlight)
		requireNamed(t, *res, "older_readers_in_flight rounds=")
	})
	t.Run("pressure reset", func(t *testing.T) {
		s, ckpt := finalBackfillFixture(t)
		pinWithRead(t, s, query)
		res := attempt(t)
		require.ErrorIs(t, s.reclaimWALPressureResetOnce(t.Context(), ckpt, res, s.walPressureHold(), false), errWALPressureHold)
		require.True(t, res.pressureResetBusy)
		requireNamed(t, *res, "pressure_reset busy=1")
	})
	t.Run("pressure reader drain", func(t *testing.T) {
		s, ckpt := finalBackfillFixture(t)
		pinWithRead(t, s, query)
		res := attempt(t)
		require.ErrorIs(t, s.reclaimWALPressureResetAfterReaderDrain(t.Context(), ckpt, res, 50*time.Millisecond), errWALReclaimReadersInFlight)
		requireNamed(t, *res, "pressure_reader_drain readers=1")
	})
	t.Run("writer turn", func(t *testing.T) {
		setWriterTurn(t, time.Hour, 200*time.Millisecond)
		s, ckpt := finalBackfillFixture(t)
		pinWithRead(t, s, query)
		res := attempt(t)
		require.ErrorIs(t, s.reclaimWALWriterTurn(t.Context(), ckpt, res), errWALPressureHold)
		requireNamed(t, *res, "writer_turn_readers")
	})
}

// A returned connection forgets its statement, which can be very large.
func TestReturnedReaderKeepsNoStatement(t *testing.T) {
	s, _ := finalBackfillFixture(t)
	s.db.SetMaxOpenConns(1)
	tx, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	const query = `SELECT count(*) FROM wal_churn`
	var n int
	require.NoError(t, tx.QueryRow(query).Scan(&n))
	conn := activeWALReaderByStatement(t, s.readGate, query)
	require.NoError(t, tx.Rollback())
	require.Eventually(t, func() bool { return conn.label.Load() == "" }, 5*time.Second, time.Millisecond,
		fmt.Sprintf("the pool connection still holds %q", conn.label.Load()))
}
