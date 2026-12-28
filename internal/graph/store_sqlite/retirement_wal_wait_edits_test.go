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

// setWriterTurn scales the writer turn. A hold longer than production's keeps a
// slow machine's scheduling small against it; what a test asserts is the ratio of
// read time to hold, which is what the design depends on.
func setWriterTurn(t *testing.T, after, hold time.Duration) {
	t.Helper()
	require.LessOrEqual(t, walReclaimWriterTurnHold, 500*time.Millisecond, "other work shares the writer and the read gate")
	prevAfter, prevHold := walReclaimWriterTurnAfter, walReclaimWriterTurnHold
	walReclaimWriterTurnAfter, walReclaimWriterTurnHold = after, hold
	t.Cleanup(func() { walReclaimWriterTurnAfter, walReclaimWriterTurnHold = prevAfter, prevHold })
}

// Cleanup that waits for the log to be reset (a retirement chunk, a base-row
// drain) gets its reset within a bounded time while edits never stop: their
// announcements overlap without a gap and the lane stays busy. About 24 MB/s of
// log, the rate measured with eight editors, against a threshold of 16 MiB. The
// writer turn comes after 2 s here (production 10 s), and its hold is long
// enough that a slow machine's reads still fit (see setWriterTurn).
func TestRetirementWaitEndsUnderContinuousEdits(t *testing.T) {
	setWriterTurn(t, 2*time.Second, 2*time.Second)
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
	// The design's bound: a turn is due walReclaimWriterTurnAfter after the first
	// failed attempt and runs at the end of the attempt then in progress. An
	// attempt has one lane budget for its short holds and one for its turn.
	bound := walReclaimWriterTurnAfter + 2*2*walReclaimLaneBudget
	ctx, cancel := context.WithTimeout(t.Context(), bound)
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

// turnAttempt is one pressure attempt on s.
func turnAttempt(t *testing.T, s *Store, db *sql.DB) (*walReclaimResult, error) {
	t.Helper()
	res := &walReclaimResult{pressure: true, attempt: &backgroundCheckpointAttempt{ctx: t.Context(), copy: &walCopyAttempt{}}}
	return res, s.reclaimWALPressureReset(t.Context(), db, res)
}

// Reads that overlap without a gap, and writes that keep landing among them, at
// the log rate of eight editors: a slow disk must still copy them faster than
// they come, or the copy uses up the hold the reads need. A turn resets the log
// when each read is shorter than its hold, although two of them are not:
// a read older than the last write stops the copy, and one that began meanwhile
// must not pin the log in its place. When each read is longer the turn fails,
// and either way neither a write nor a read waits longer than the hold.
func TestWriterTurnOutlastsOneOfTheOverlappingReads(t *testing.T) {
	const hold = 2 * time.Second
	for _, tc := range []struct {
		name  string
		read  time.Duration
		reset bool
	}{{"read_fits", hold * 6 / 10, true}, {"read_outlasts", hold * 3 / 2, false}} {
		t.Run(tc.name, func(t *testing.T) {
			setWriterTurn(t, time.Hour, hold)
			s, db := finalBackfillFixture(t)
			defer s.AnnounceWrite()()
			stop := make(chan struct{})
			var wg sync.WaitGroup
			defer func() { close(stop); wg.Wait() }()
			loop := func(delay time.Duration, body func(k int)) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					time.Sleep(delay)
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
			const readers = 4
			for i := range time.Duration(readers) {
				loop(i*tc.read/readers, func(int) {
					tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
					if err != nil {
						return
					}
					var n int
					_ = tx.QueryRow(`SELECT count(*) FROM wal_churn WHERE id = 1`).Scan(&n)
					select {
					case <-stop:
					case <-time.After(tc.read):
					}
					_ = tx.Rollback()
				})
			}
			for range 2 {
				loop(0, func(k int) {
					_ = churnWriteOnce(s, k)
					time.Sleep(80 * time.Millisecond) // about 24 MB/s of log
				})
			}
			time.Sleep(tc.read + tc.read/2) // every reader has overlapped the writes

			res := &walReclaimResult{pressure: true, attempt: &backgroundCheckpointAttempt{ctx: t.Context(), copy: &walCopyAttempt{}}}
			err := s.reclaimWALWriterTurn(t.Context(), db, res)
			readWait := time.Duration(s.readGate.maxWaitNano.Load())
			t.Logf("reset=%t writer=%s read_wait_max=%s reason=%q", err == nil, res.writerSpent, readWait, res.reason)
			if tc.reset {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errWALPressureHold)
				require.Contains(t, res.reason, "writer_turn_readers")
			}
			slack := testTimingSlack(100 * time.Millisecond)
			require.LessOrEqual(t, res.writerSpent, hold+slack)
			require.LessOrEqual(t, readWait, hold+slack)
			require.False(t, s.readGate.closed.Load())
		})
	}
}

// What the edits wrote before a turn is copied before it takes the writer: on a
// slow disk that copy would otherwise use up the hold the reads need.
func TestWriterTurnCopiesTheLogBeforeItsHold(t *testing.T) {
	setWriterTurn(t, time.Hour, 2*time.Second)
	s, db := finalBackfillFixture(t)
	growWAL(t, s, 32)
	remaining := func() uint32 {
		snap, ok := readWALIndexSnapshot(s.dbPath)
		require.True(t, ok)
		return snap.MxFrame - snap.NBackfill
	}
	require.NotZero(t, remaining())
	held := -1
	previous := walReclaimCreditPassiveQueryerObserver
	walReclaimCreditPassiveQueryerObserver = func(context.Context, *Store, *sql.DB) (walCheckpointQueryer, func()) {
		held = int(remaining())
		return db, nil
	}
	defer func() { walReclaimCreditPassiveQueryerObserver = previous }()
	res := &walReclaimResult{pressure: true, attempt: &backgroundCheckpointAttempt{ctx: t.Context(), copy: &walCopyAttempt{}}}
	require.NoError(t, s.reclaimWALWriterTurn(t.Context(), db, res))
	require.Zero(t, held, "frames left to copy when the hold began")
	require.True(t, walLogIsReset(s.dbPath, s.dbPath+"-wal"))
}

// Writers that always queue, and a reader that outlasts a short hold, refuse
// every short hold. Once that has lasted for walReclaimWriterTurnAfter one
// attempt takes a turn, and the next has to wait as long again.
func TestPressureResetTakesATurnWhenEditsNeverLetItIn(t *testing.T) {
	setWriterTurn(t, 10*time.Second, 2*time.Second)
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
	starved := &s.walReclaim.starvation
	starved.note(&walReclaimResult{pressure: true, outcome: walReclaimDeferred}, time.Now())
	res, err := turnAttempt(t, s, db)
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
	res, err = turnAttempt(t, s, db)
	require.NoError(t, err)
	require.NotNil(t, reader.Load())
	require.True(t, walLogIsReset(s.dbPath, s.dbPath+"-wal"))
	require.Greater(t, res.writerSpent, walReclaimPressureHold, "the reset did not wait for the reader")
	require.False(t, starved.turnDue(time.Now()), "a second turn right after the first")
}

// A turn yields to an interactive read, but not for good: calls from several
// sessions can overlap without a gap.
func TestWriterTurnYieldsToInteractiveReadsForABoundedTime(t *testing.T) {
	setWriterTurn(t, 10*time.Second, 2*time.Second)
	s, db := finalBackfillFixture(t)
	defer s.AnnounceWrite()()
	defer s.AnnounceInteractiveRead()()
	starved := &s.walReclaim.starvation
	starved.since.Store(time.Now().Add(-walReclaimWriterTurnAfter).UnixNano())
	res, err := turnAttempt(t, s, db)
	require.ErrorIs(t, err, errWALReclaimInteractiveRead)
	require.Zero(t, res.writerHolds)

	starved.since.Store(time.Now().Add(-3 * walReclaimWriterTurnAfter).UnixNano())
	_, err = turnAttempt(t, s, db)
	require.NoError(t, err)
	require.True(t, walLogIsReset(s.dbPath, s.dbPath+"-wal"))
}
