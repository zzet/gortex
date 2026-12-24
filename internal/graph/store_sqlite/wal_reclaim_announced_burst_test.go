package store_sqlite

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// An announcement covers an edit from its admission to its route flip, most of
// which needs no writer. With several editors some announcement is always
// held, so a pressure reset that waits for a moment without one never runs. A
// writer actually parked on the gate still wins, before and during the hold.
func TestPressureResetRunsBetweenTheWritesOfAnnouncedEdits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pressure bool
		reset    bool
	}{{"pressure", true, true}, {"below_pressure", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := finalBackfillFixture(t)
			lane := &fakeBuildLane{}
			lane.install(s)
			lane.held.Store(true)
			defer s.AnnounceWrite()()
			res := &walReclaimResult{pressure: tc.pressure}
			err := s.reclaimWALPressureResetOnce(t.Context(), db, res, walReclaimResetHold, false)
			require.Equal(t, tc.reset, walLogIsReset(s.dbPath, s.dbPath+"-wal"), "err=%v", err)
			if !tc.reset {
				require.ErrorIs(t, err, errWALReclaimWriterWaiting)
				require.Zero(t, res.writerHolds)
			}
		})
	}
}

func TestPressureResetUnderAnAnnouncementYieldsToAParkedWriter(t *testing.T) {
	s, db := finalBackfillFixture(t)
	defer s.AnnounceWrite()()
	parked := make(chan error, 1)
	cause := make(chan error, 1)
	var entered atomic.Bool
	walPressureResetHook = func(ctx context.Context) { // a slow reset: the edit reaches its write
		entered.Store(true)
		go func() { parked <- churnWriteOnce(s, 1) }()
		<-ctx.Done()
		cause <- context.Cause(ctx)
	}
	defer func() { walPressureResetHook = nil }()
	err := s.reclaimWALPressureResetOnce(t.Context(), db, &walReclaimResult{pressure: true}, walReclaimResetHold, false)
	require.Error(t, err)
	require.True(t, entered.Load(), "the reset never took its hold: %v", err)
	require.NoError(t, <-parked)
	require.ErrorIs(t, <-cause, walParkedDemand)
	require.False(t, walLogIsReset(s.dbPath, s.dbPath+"-wal"))
}

// Eight editors whose announcements overlap without a gap, a build lane that
// stays busy, short writes with free time between them, and readers. The
// production sizes are divided by 16 and its times by 4: 23.5 MB/s of log at a
// 256 MiB threshold becomes 5.9 MB/s at 16 MiB.
func TestPerformanceReclaimBoundsTheLogUnderOverlappingAnnouncements(t *testing.T) {
	// GORTEX_STORE_DEFAULTS_ANNOUNCED=1 runs the daemon's sizes and times (it
	// writes about 1.4 GiB of log, so not in the ordinary suite).
	defaults := os.Getenv("GORTEX_STORE_DEFAULTS_ANNOUNCED") == "1"
	runFor, pause, slow, limit := 15*time.Second, 160*time.Millisecond, time.Duration(1), int64(64<<20)
	if defaults {
		runFor, pause, slow, limit = 60*time.Second, 38*time.Millisecond, 4, 768<<20
	} else {
		setCopyBudget(t, 128<<20, 1<<20, 0)
		t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "16")
		t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_CEILING_MB", "128")
		setWALReclaimCadence(t, 1250*time.Millisecond, 1250*time.Millisecond, 1250*time.Millisecond)
	}
	s, path := openWALReclaimStore(t)
	defer func() { _ = s.Close() }()
	seedWALChurnTable(t, s)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	loop := func(n int, body func(worker, k int) error) {
		for w := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(w) * 60 * time.Millisecond)
				for k := 0; ; k++ {
					select {
					case <-stop:
						return
					default:
					}
					if err := body(w, k); err != nil {
						errs <- err
						return
					}
				}
			}()
		}
	}
	loop(8, func(int, int) error {
		release := s.AnnounceWrite()
		time.Sleep(slow * 500 * time.Millisecond)
		release()
		return nil
	})
	loop(5, func(w, _ int) error {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		var n int
		err = tx.QueryRow(`SELECT count(*) FROM wal_churn WHERE id % 97 = 0`).Scan(&n)
		hold := slow * time.Duration(10+15*w) * time.Millisecond
		if w == 4 {
			hold = slow * 900 * time.Millisecond // the 3.6 s scan the retained runs show
		}
		time.Sleep(hold)
		_ = tx.Rollback()
		time.Sleep(4 * hold)
		return err
	})
	var maxWAL int64
	var maxWait time.Duration
	var written int64
	deadline := time.Now().Add(runFor)
	for k := 0; time.Now().Before(deadline); k++ {
		before := time.Now()
		s.writeMu.Lock()
		maxWait = max(maxWait, time.Since(before))
		s.writeMu.Unlock()
		require.NoError(t, churnWriteOnce(s, k))
		written++
		maxWAL = max(maxWAL, walFileSize(path+"-wal"))
		time.Sleep(pause)
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
	st, cp := s.WALReclaimStats(), s.WALCopyStats()
	t.Logf("writes=%d wal_max=%.1fMiB resets=%d attempts=%d pressure_runs=%d lane_resets=%d give_ups=%d intent=%d parked=%d last=%s/%s hold_max=%s gate_wait_max=%s",
		written, float64(maxWAL)/(1<<20), st.Resets, st.Attempts, cp.PressureRuns, cp.PressureLaneResets, cp.PressureGiveUps,
		st.CancelledWriteIntent, st.CancelledWriterParked, st.LastOutcome, st.LastReason, st.WriterHoldMax, maxWait)
	require.Positive(t, cp.PressureLaneResets, "no reset ran while edits were announced")
	require.Less(t, maxWAL, limit, "the log outgrew the pressure mark plus the writes of a few attempts")
}
