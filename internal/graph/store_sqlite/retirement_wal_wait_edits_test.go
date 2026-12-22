package store_sqlite

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Cleanup that waits for the log to be reset (a retirement chunk, a base-row
// drain) gets its reset within a bounded time while edits never stop: their
// announcements overlap without a gap and the lane stays busy. About 24 MB/s of
// log, the rate measured with eight editors, against a threshold of 16 MiB. The
// writer turn comes after 2 s here (production 10 s).
func TestRetirementWaitEndsUnderContinuousEdits(t *testing.T) {
	previous := walReclaimWriterTurnAfter
	walReclaimWriterTurnAfter = 2 * time.Second
	t.Cleanup(func() { walReclaimWriterTurnAfter = previous })
	setCopyBudget(t, 128<<20, 1<<20, 0)
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "16")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_CEILING_MB", "1024")
	s, _ := openWALReclaimStore(t)
	defer func() { _ = s.Close() }()
	seedWALChurnTable(t, s)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer s.AnnounceWrite()() // some edit is always announced
	for k := 0; s.retirementLogBytes() < 16<<20; k++ {
		require.NoError(t, churnWriteOnce(s, k))
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var maxWait atomic.Int64
	loop := func(n int, body func(k int)) {
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; ; k++ {
					select {
					case <-stop:
						return
					default:
						body(k)
					}
				}
			}()
		}
	}
	// Overlapping reads: without one, a commit restarts a fully copied log by
	// itself and nothing here needs the reclaim.
	loop(5, func(int) {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return
		}
		var n int
		_ = tx.QueryRow(`SELECT count(*) FROM wal_churn WHERE id % 97 = 0`).Scan(&n)
		time.Sleep(120 * time.Millisecond)
		_ = tx.Rollback()
		time.Sleep(30 * time.Millisecond)
	})
	time.Sleep(50 * time.Millisecond)
	loop(4, func(k int) {
		before := time.Now()
		s.writeMu.Lock()
		waited := int64(time.Since(before))
		s.writeMu.Unlock()
		for old := maxWait.Load(); waited > old && !maxWait.CompareAndSwap(old, waited); old = maxWait.Load() {
		}
		_ = churnWriteOnce(s, k)
		time.Sleep(160 * time.Millisecond)
	})
	started := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var episode retirementWALEpisode
	err := s.awaitWALUnderCeiling(ctx, 0, &episode)
	waited := time.Since(started)
	close(stop)
	wg.Wait()
	st := s.WALReclaimStats()
	t.Logf("waited=%s resets=%d attempts=%d intent=%d parked=%d last=%s/%s hold_max=%s writer_wait_max=%s",
		waited, st.Resets, st.Attempts, st.CancelledWriteIntent, st.CancelledWriterParked, st.LastOutcome, st.LastReason,
		st.WriterHoldMax, time.Duration(maxWait.Load()))
	require.NoError(t, err)
	require.NoError(t, ctx.Err(), "no reset while edits kept coming")
}

// Announcements that have overlapped for longer than editIntentStandDownMax stop
// counting as a busy lane; a requested reset must still run under them.
func TestRequestedResetRunsUnderLongOverlappingAnnouncements(t *testing.T) {
	previous := editIntentStandDownMax
	editIntentStandDownMax = -1
	defer func() { editIntentStandDownMax = previous }()
	s, db := finalBackfillFixture(t)
	(&fakeBuildLane{}).install(s)
	defer s.AnnounceWrite()()
	require.False(t, s.buildLaneBusy())
	s.RequestWALReclaim()
	wal := s.dbPath + "-wal"
	cfg := walReclaimConfig{thresholdBytes: 1, ceilingBytes: 1 << 30, readerWait: time.Second, drainDeadline: time.Second, truncateBudget: time.Second}
	res := s.reclaimWALOnce(cfg, db, wal)
	require.Equal(t, walReclaimReset, res.outcome, res.reason)
	require.True(t, walLogIsReset(s.dbPath, wal))
}

// Writers that always queue, and a reader older than the last write that
// outlasts a short hold, refuse every short hold. Once that has lasted for
// walReclaimWriterTurnAfter one attempt takes a longer hold among the writers,
// and the next has to wait as long again.
func TestPressureResetTakesATurnWhenEditsNeverLetItIn(t *testing.T) {
	s, db := finalBackfillFixture(t)
	defer s.AnnounceWrite()()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer func() { close(stop); wg.Wait() }()
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s.writeMu.Lock()
				time.Sleep(5 * time.Millisecond)
				s.writeMu.Unlock()
			}
		}()
	}
	require.Eventually(t, func() bool { return s.writeMu.waiting() == 2 }, 5*time.Second, time.Millisecond)
	attempt := func() (*walReclaimResult, error) {
		// urgent with a slow tail: the adaptive slice, refused in a burst, must
		// not end the attempt before its turn.
		res := &walReclaimResult{pressure: true, urgent: true, slowTail: &walReclaimSlowTail{copyElapsed: time.Second}, attempt: &backgroundCheckpointAttempt{ctx: t.Context(), copy: &walCopyAttempt{}}}
		return res, s.reclaimWALPressureReset(t.Context(), db, res)
	}
	starved := &s.walReclaim.starvation
	starved.note(&walReclaimResult{pressure: true, outcome: walReclaimDeferred}, time.Now())
	res, err := attempt()
	require.ErrorIs(t, err, errWALReclaimWriterWaiting)
	require.Zero(t, res.writerHolds)

	starved.since.Store(time.Now().Add(-walReclaimWriterTurnAfter).UnixNano())
	var reader atomic.Pointer[sql.Tx]
	walReclaimCreditPassiveQueryerObserver = func(context.Context, *Store, *sql.DB) (walCheckpointQueryer, func()) {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err == nil {
			var n int
			_ = tx.QueryRow(`SELECT count(*) FROM wal_churn`).Scan(&n)
			reader.Store(tx)
			time.AfterFunc(walReclaimPressureHold+20*time.Millisecond, func() { _ = tx.Rollback() })
		}
		return db, nil
	}
	defer func() { walReclaimCreditPassiveQueryerObserver = nil }()
	res, err = attempt()
	require.NoError(t, err)
	require.NotNil(t, reader.Load())
	require.True(t, walLogIsReset(s.dbPath, s.dbPath+"-wal"))
	require.Greater(t, res.writerSpent, walReclaimPressureHold, "the reset did not wait for the reader")
	require.False(t, starved.turnDue(time.Now()), "a second turn right after the first")
}
