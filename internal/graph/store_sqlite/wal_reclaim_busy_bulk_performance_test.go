//go:build performance

package store_sqlite

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The load of a daemon whose agents edit while a base generation is written:
// a generation bulk window drains, a second background producer (the Go type
// check's apply) holds the writer most of the time, the build lane stays busy
// and some checkout refresh is always announced.
//
// The production sizes are divided by 16 and the times by 4, as in
// TestPerformanceReclaimBoundsTheLogUnderOverlappingAnnouncements: 256 MiB
// becomes 16 MiB, the 2 GiB ceiling 128 MiB, 35 MB/s of log about 9 MB/s.
func TestPerformanceBusyBulkWindowGetsResets(t *testing.T) {
	for _, tc := range []busyBulkLoad{
		{name: "announced"},
		{name: "contended", contended: true},
		{name: "contended_checkout_waits", contended: true, checkout: true},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t) })
	}
}

type busyBulkLoad struct {
	name      string
	contended bool // the second producer keeps the writer about 90% of the time
	checkout  bool // a checkout build polls for headroom and asks for a reclaim
}

func (load busyBulkLoad) run(t *testing.T) {
	setCopyBudget(t, 128<<20, 1<<20, 0)
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "16")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_CEILING_MB", "128")
	setWALReclaimCadence(t, 1250*time.Millisecond, 1250*time.Millisecond, 1250*time.Millisecond)
	floor, spacing, after, inPlace := walReclaimCeilingFloor, walReclaimLeaseOverrideSpacing, walReclaimWriterTurnAfter, walShrinkInPlaceBytes
	walReclaimCeilingFloor, walReclaimLeaseOverrideSpacing, walReclaimWriterTurnAfter, walShrinkInPlaceBytes = 0, 7500*time.Millisecond, 2500*time.Millisecond, 32<<20
	t.Cleanup(func() {
		walReclaimCeilingFloor, walReclaimLeaseOverrideSpacing, walReclaimWriterTurnAfter, walShrinkInPlaceBytes = floor, spacing, after, inPlace
	})
	s, path := openWALReclaimStore(t)
	defer func() { _ = s.Close() }()
	seedWALChurnTable(t, s)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	engaged, err := s.BeginGenerationBulkLoad(77)
	require.NoError(t, err)
	require.True(t, engaged)
	defer func() { require.NoError(t, s.EndGenerationBulkLoadFor(77)) }()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 32)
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
	write := func(sql string, arg any, hold time.Duration) error {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		tx, err := s.beginWriteContext(context.Background())
		if err != nil {
			return err
		}
		if _, err := tx.Exec(sql, arg); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		time.Sleep(hold) // the rest of the slice
		return nil
	}
	// Checkout refreshes, announced from their ticket to their route flip.
	loop(4, func(int, int) error {
		release := s.AnnounceCheckoutRefresh()
		time.Sleep(500 * time.Millisecond)
		release()
		return nil
	})
	loop(3, func(w, _ int) error {
		tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		var n int
		err = tx.QueryRow(`SELECT count(*) FROM wal_churn WHERE id % 97 = 0`).Scan(&n)
		read := time.Duration(10+15*w) * time.Millisecond
		time.Sleep(read)
		_ = tx.Rollback()
		time.Sleep(4 * read)
		return err
	})
	var waits []time.Duration // one edit's small write at a time
	loop(1, func(_, k int) error {
		time.Sleep(100 * time.Millisecond)
		release := s.AnnounceWrite()
		defer release()
		started := time.Now()
		err := write(`UPDATE wal_churn SET payload = randomblob(1024) WHERE id = ?`, k%4000+1, 0)
		waits = append(waits, time.Since(started))
		return err
	})
	loop(1, func(_, k int) error { // the window's drain: 1 MiB of log
		time.Sleep(400 * time.Millisecond)
		return write(`UPDATE wal_churn SET payload = randomblob(1024) WHERE id % 16 = ?`, k%16, 0)
	})
	loop(1, func(_, k int) error { // the second producer: 2 MiB per slice
		hold := time.Duration(0)
		if load.contended {
			hold = 180 * time.Millisecond
		}
		time.Sleep(200*time.Millisecond - hold)
		return write(`UPDATE wal_churn SET payload = randomblob(1024) WHERE id % 8 = ?`, k%8, hold)
	})

	var maxWAL int64
	var refused, longest time.Duration
	var ready, asked time.Duration
	last := time.Now()
	started := last
	for deadline := last.Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		maxWAL = max(maxWAL, walFileSize(path+"-wal"))
		now := time.Now()
		if s.RefreshWALReady() {
			refused, ready = 0, ready+now.Sub(last)
		} else {
			refused += now.Sub(last)
			longest = max(longest, refused)
			if load.checkout && now.Sub(started)-asked >= 250*time.Millisecond {
				asked = now.Sub(started)
				s.RequestWALReclaim()
			}
		}
		last = now
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
	st, cp := s.WALReclaimStats(), s.WALCopyStats()
	slices.Sort(waits)
	t.Logf("wal_max=%.1fMiB resets=%d attempts=%d overrides=%d give_ups=%d intent=%d parked=%d no_headroom_max=%s headroom=%s shrunk=%d/%.0fMiB slice_max=%s hold_max=%s edit_p50=%s edit_p95=%s edit_max=%s last=%s/%s",
		float64(maxWAL)/(1<<20), st.Resets, st.Attempts, st.LeaseOverrides, cp.PressureGiveUps, st.CancelledWriteIntent, st.CancelledWriterParked,
		longest.Round(100*time.Millisecond), ready.Round(100*time.Millisecond), st.ShrinkSlices, float64(st.ShrinkBytes)/(1<<20), st.ShrinkSliceHoldMax.Round(time.Millisecond), st.WriterHoldMax.Round(time.Millisecond), waits[len(waits)/2].Round(time.Millisecond), waits[len(waits)*95/100].Round(time.Millisecond),
		waits[len(waits)-1].Round(time.Millisecond), st.LastOutcome, st.LastReason)
	require.Positive(t, st.Resets, "no reset ran inside the busy bulk window")
}
