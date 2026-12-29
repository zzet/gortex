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

func warmupWALFixture(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	s, db := finalBackfillFixture(t)
	stopStoreBackgroundReaders(s)
	s.walReclaim.update(func(st *WALReclaimStats) {
		st.ThresholdBytes = 1 << 20
		st.CeilingBytes = 32 << 20
	})
	oldPoll := retirementWALWaitPoll
	retirementWALWaitPoll = 10 * time.Millisecond
	t.Cleanup(func() { retirementWALWaitPoll = oldPoll })
	return s, db
}

func startWarmupFixtureReclaimer(t *testing.T, s *Store, thresholdMB, ceilingMB string) {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", thresholdMB)
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_CEILING_MB", ceilingMB)
	oldFloor := walReclaimCeilingFloor
	walReclaimCeilingFloor = 1 << 20
	t.Cleanup(func() { walReclaimCeilingFloor = oldFloor })
	setWALReclaimCadence(t, time.Hour, 10*time.Millisecond, 20*time.Millisecond)
	stop := make(chan struct{})
	s.stopCheckpoint = stop
	join := s.startWALReclaimLoop(s.dbPath + "-wal")
	t.Cleanup(func() {
		close(stop)
		join()
	})
}

// RESTART and the next commit can reuse a correctly reset allocation larger
// than the pressure trigger. Requiring the physical file below that trigger
// would strand a valid warm store even though the next bounded chunk fits.
func TestWarmupWALWaitReusesExistingResetAllocation(t *testing.T) {
	s, db := warmupWALFixture(t)
	_, err := checkpointWALOnceOn(t.Context(), db, "RESTART")
	require.NoError(t, err)
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(`UPDATE wal_churn SET payload='reused-allocation' WHERE id=1`)
	s.writeMu.Unlock()
	require.NoError(t, err)
	physical := walFileSize(s.dbPath + "-wal")
	require.Greater(t, physical, int64(1<<20))
	require.Less(t, s.retirementLogBytes(), int64(1<<20))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, s.AwaitWarmupWAL(ctx))
	require.NoError(t, churnWriteOnce(s, 0))
	require.LessOrEqual(t, walFileSize(s.dbPath+"-wal"), int64(32<<20))
}

func TestWarmupWALWaitKeepsPhysicalHeadroomAfterLogicalReset(t *testing.T) {
	s, db := warmupWALFixture(t)
	_, err := checkpointWALOnceOn(t.Context(), db, "RESTART")
	require.NoError(t, err)
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(`UPDATE wal_churn SET payload='logical-reset-only' WHERE id=1`)
	s.writeMu.Unlock()
	require.NoError(t, err)
	s.walReclaim.update(func(st *WALReclaimStats) { st.CeilingBytes = 8 << 20 })
	before := walFileSize(s.dbPath + "-wal")
	require.Greater(t, before, int64(4<<20))
	require.Less(t, s.retirementLogBytes(), int64(1<<20))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.AwaitWarmupWAL(ctx), context.DeadlineExceeded)
	require.Equal(t, before, walFileSize(s.dbPath+"-wal"), "logical reset bypassed physical headroom")
	startWarmupFixtureReclaimer(t, s, "1", "8")
	progress, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	require.NoError(t, s.AwaitWarmupWAL(progress), "production nudge must reclaim an otherwise reusable allocation")
	require.LessOrEqual(t, walFileSize(s.dbPath+"-wal"), int64(4<<20))
}

// Exercise the production large-file shrink branch as well as the small-file
// TRUNCATE path above. Extending only dead space after a real restart leaves a
// valid reusable WAL prefix; no synthetic frontier or successful copy is forged.
func TestWarmupWALWaitReclaimsLargeRetainedAllocation(t *testing.T) {
	s, db := warmupWALFixture(t)
	_, err := checkpointWALOnceOn(t.Context(), db, "RESTART")
	require.NoError(t, err)
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(`UPDATE wal_churn SET payload='large-retained-allocation' WHERE id=1`)
	if err == nil {
		err = os.Truncate(s.dbPath+"-wal", walShrinkInPlaceBytes+walShrinkKeepBytes)
	}
	s.writeMu.Unlock()
	require.NoError(t, err)
	require.Greater(t, walFileSize(s.dbPath+"-wal"), int64(512<<20))
	require.Less(t, s.retirementLogBytes(), int64(1<<20))
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)
	releaseWriter := s.AnnounceWrite()
	defer func() { releaseWriter() }()
	startWarmupFixtureReclaimer(t, s, "1", "1024")
	refused, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	require.ErrorIs(t, s.AwaitWarmupWAL(refused), context.DeadlineExceeded)
	stop()
	require.Zero(t, s.warmupWALWaiters.Load(), "refused producer retained its lane exception")
	require.Zero(t, s.WALReclaimStats().ShrinkSlices, "warm wait bypassed foreground writer priority")
	require.Equal(t, walShrinkInPlaceBytes+walShrinkKeepBytes, walFileSize(s.dbPath+"-wal"))
	releaseWriter()
	releaseWriter = func() {}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.AwaitWarmupWAL(ctx))
	require.Zero(t, s.warmupWALWaiters.Load(), "admitted producer retained its lane exception")
	require.Eventually(t, func() bool { return s.WALReclaimStats().ShrinkSlices > 0 }, time.Second, time.Millisecond,
		"production nudge did not shrink retained dead space")
	require.LessOrEqual(t, walFileSize(s.dbPath+"-wal"), int64(512<<20))
	var payload string
	require.NoError(t, s.db.QueryRow(`SELECT payload FROM wal_churn WHERE id=1`).Scan(&payload))
	require.Equal(t, "large-retained-allocation", payload)
}

func TestWarmupWALWaitReclaimsInsideGenerationWindowWithWaitingTicket(t *testing.T) {
	s, _ := warmupWALFixture(t)
	(&fakeBuildLane{}).install(s)
	require.NoError(t, s.CheckpointWAL())
	t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", "0")
	const generation = 77
	engaged, err := s.BeginGenerationBulkLoad(generation)
	require.NoError(t, err)
	require.True(t, engaged)
	defer func() { require.NoError(t, s.EndGenerationBulkLoadFor(generation)) }()
	for k := range 3 {
		_, err := boundChurnWrite(s, k)
		require.NoError(t, err)
	}
	require.Greater(t, s.retirementLogBytes(), int64(1<<20))
	require.Less(t, s.retirementLogBytes(), int64(32<<20))
	releaseTicket := s.AnnounceCheckoutRefresh()
	defer releaseTicket()
	// One writer holds the gate and another one queues behind it.
	s.writeMu.Lock()
	queued := make(chan struct{})
	go func() {
		defer close(queued)
		s.writeMu.Lock()
		s.writeMu.Unlock() //nolint:staticcheck // only the queueing matters
	}()
	releaseWriter := sync.OnceFunc(func() { s.writeMu.Unlock(); <-queued })
	defer releaseWriter()
	startWarmupFixtureReclaimer(t, s, "1", "32")

	blocked, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	require.ErrorIs(t, s.AwaitWarmupWAL(blocked), context.DeadlineExceeded, "the competing writer must retain priority")
	require.Greater(t, s.retirementLogBytes(), int64(1<<20))
	releaseWriter()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.AwaitWarmupWAL(ctx), "the next chunk must not wait for the bulk window to end")
	require.Less(t, s.retirementLogBytes(), int64(1<<20))
	gotGeneration, active := s.InGenerationBulkLoad()
	require.True(t, active)
	require.EqualValues(t, generation, gotGeneration)
	require.True(t, s.WriteWanted(), "reclaim must not release the checkout ticket")
	_, err = boundChurnWrite(s, 3)
	require.NoError(t, err)
}

func belowThresholdWALFixture(t *testing.T) *Store {
	t.Helper()
	s, _ := warmupWALFixture(t)
	require.NoError(t, s.CheckpointWAL())
	t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", "0")
	const halfCeiling = 8 << 20
	const threshold = 12 << 20
	walPath := s.dbPath + "-wal"
	for k := 0; k < 16 && walFileSize(walPath) <= halfCeiling; k++ {
		_, err := boundChurnWrite(s, k)
		require.NoError(t, err)
	}
	require.Greater(t, s.retirementLogBytes(), int64(halfCeiling))
	require.Less(t, walFileSize(walPath), int64(threshold))
	startWarmupFixtureReclaimer(t, s, "12", "16")
	require.False(t, s.RefreshWALReady())
	return s
}

func TestWarmupWALWaitReclaimsPhysicalPressureBelowThreshold(t *testing.T) {
	s := belowThresholdWALFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.AwaitWarmupWAL(ctx))
	require.LessOrEqual(t, walFileSize(s.dbPath+"-wal"), int64(8<<20))
}

func TestBackgroundWALRequestRestoresHeadroomBelowThreshold(t *testing.T) {
	s := belowThresholdWALFixture(t)
	cfg := resolveWALReclaimConfig()
	walPath := s.dbPath + "-wal"
	require.False(t, s.sampleWALReclaim(walPath, cfg).due)
	s.walReclaimRequestedAt.Store(time.Now().Add(-walReclaimRequestWindow - time.Second).UnixNano())
	require.False(t, s.sampleWALReclaim(walPath, cfg).due, "expired request still triggers reclaim")

	// The fixture polls hourly. The request alone must admit and wake a
	// real reset, without a waiting producer, another write or a checkpoint.
	s.RequestWALReclaim()
	require.Eventually(t, s.RefreshWALReady, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, s.warmupWALWaiters.Load())
	require.False(t, s.sampleWALReclaim(walPath, cfg).due, "headroom restored but reclaim is still due")
}

// This is a producer boundary: no next chunk is allocated while an older
// reader prevents progress. Cancellation refuses it; a real reader release
// plus checkpoint admits the next actual bounded write.
func TestWarmupWALWaitGatesNextAllocationUntilReaderProgress(t *testing.T) {
	for _, kind := range []string{"cancel", "deadline", "reader_release"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := warmupWALFixture(t)
			pin, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			defer func() { _ = pin.Rollback() }()
			var count int
			require.NoError(t, pin.QueryRow(`SELECT count(*) FROM wal_churn`).Scan(&count))
			require.NoError(t, churnWriteOnce(s, 0))
			require.NoError(t, churnWriteOnce(s, 1))
			require.Greater(t, s.retirementLogBytes(), int64(1<<20))
			before := walFileSize(s.dbPath + "-wal")
			startWarmupFixtureReclaimer(t, s, "1", "32")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if kind == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
			}
			var allocations atomic.Int64
			done := make(chan error, 1)
			go func() {
				err := s.AwaitWarmupWAL(ctx)
				if err == nil {
					allocations.Add(1)
					err = churnWriteOnce(s, 1)
				}
				done <- err
			}()
			joined := false
			defer func() {
				cancel()
				if !joined {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("owned warmup boundary did not join")
					}
				}
			}()
			require.Eventually(t, func() bool { return s.walReclaimRequestedAt.Load() != 0 }, 2*time.Second, time.Millisecond,
				"warmup did not request the existing production reclaim")
			require.Zero(t, allocations.Load())
			require.Equal(t, before, walFileSize(s.dbPath+"-wal"), "refused producer allocated another chunk")
			switch kind {
			case "reader_release":
				require.NoError(t, pin.Rollback())
			case "cancel":
				cancel()
			}
			select {
			case err = <-done:
				joined = true
			case <-time.After(2 * time.Second):
				cancel()
				t.Fatal("warmup boundary did not join")
			}
			if kind == "reader_release" {
				require.NoError(t, err)
				require.EqualValues(t, 1, allocations.Load())
				require.LessOrEqual(t, walFileSize(s.dbPath+"-wal"), int64(32<<20))
			} else {
				want := error(context.Canceled)
				if kind == "deadline" {
					want = context.DeadlineExceeded
				}
				require.ErrorIs(t, err, want)
				require.Zero(t, allocations.Load())
				require.Equal(t, before, walFileSize(s.dbPath+"-wal"))
			}
			require.Zero(t, s.warmupWALWaiters.Load(), "finished boundary retained its lane exception")
		})
	}
}

// A warm-up refusal is typed only when the reclaim ran out of time, so the
// daemon can retry the refused repository; the caller's own cancellation is
// returned unwrapped.
func TestWarmupWALRefusalIsTypedOnlyForReclaimTimeout(t *testing.T) {
	s, db := warmupWALFixture(t)
	_, err := checkpointWALOnceOn(t.Context(), db, "RESTART")
	require.NoError(t, err)
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(`UPDATE wal_churn SET payload='over-headroom' WHERE id=1`)
	s.writeMu.Unlock()
	require.NoError(t, err)
	s.walReclaim.update(func(st *WALReclaimStats) { st.CeilingBytes = 8 << 20 })
	require.Greater(t, walFileSize(s.dbPath+"-wal"), int64(4<<20))

	oldMax := retirementWALWaitMax
	t.Cleanup(func() { retirementWALWaitMax = oldMax })

	retirementWALWaitMax = 50 * time.Millisecond
	err = s.AwaitWarmupWAL(t.Context())
	require.ErrorIs(t, err, ErrWarmupWALPressure)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	retirementWALWaitMax = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = s.AwaitWarmupWAL(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrWarmupWALPressure)
}
