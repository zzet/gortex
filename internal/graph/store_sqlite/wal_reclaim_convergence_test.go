package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func f2CheckpointFixture(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	return finalBackfillFixture(t)
}

// Register the join before fixture cleanup. Tests unblock their owned work
// with a defer, including on an assertion failure.
func f2Async[T any](t *testing.T, run func() T) func() T {
	t.Helper()
	done := make(chan struct{})
	var result T
	go func() {
		defer close(done)
		result = run()
	}()
	join := func() T {
		t.Helper()
		select {
		case <-done:
			return result
		case <-time.After(5 * time.Second):
			t.Fatal("owned WAL work did not finish")
			var zero T
			return zero
		}
	}
	t.Cleanup(func() { join() })
	return join
}

func f2Wait(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not reach %s", what)
	}
}

func f2WritePayload(ctx context.Context, s *Store, payload string) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `UPDATE wal_churn SET payload = ? WHERE id = 1`, payload); err != nil {
		return err
	}
	return tx.Commit()
}

func f2Reader(t *testing.T, s *Store, query string) (*sql.Tx, string) {
	t.Helper()
	reader, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Rollback() })
	var payload string
	require.NoError(t, reader.QueryRowContext(t.Context(), query).Scan(&payload))
	return reader, payload
}

func f2BulkFixture(t *testing.T) (*Store, *sql.DB, walReclaimConfig) {
	t.Helper()
	s, ckpt := f2CheckpointFixture(t)
	previous := walReclaimCeilingFloor
	walReclaimCeilingFloor = 1 << 20
	t.Cleanup(func() { walReclaimCeilingFloor = previous })
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "1")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_CEILING_MB", "2")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_HARD_CAP_MB", "64")
	t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", "0")
	cfg := resolveWALReclaimConfig()
	s.installWALBound(cfg)
	growWAL(t, s, 5)
	engaged, err := s.BeginGenerationBulkLoad(77)
	require.NoError(t, err)
	require.True(t, engaged)
	t.Cleanup(func() { require.NoError(t, s.EndGenerationBulkLoadFor(77)) })
	path := s.dbPath + "-wal"
	require.GreaterOrEqual(t, walFileSize(path), cfg.ceilingBytes)
	require.Less(t, walFileSize(path), walReclaimLastResortBytes(cfg))
	return s, ckpt, cfg
}

func TestWALReclaimEmergencyBrakeConvergesBusyBulkWindowOverCeiling(t *testing.T) {
	t.Run("back_to_back_bulk_commits", func(t *testing.T) {
		s, ckpt, cfg := f2BulkFixture(t)
		s.walCopy.sawBusy(time.Now())
		require.True(t, s.walCopy.editing(time.Now()))
		require.Nil(t, s.writeMu.admit.Load(), "the ordinary bound is disabled")
		const query = `SELECT payload FROM wal_churn WHERE id = 1`
		pin, _ := f2Reader(t, s, query)
		defer func() { _ = pin.Rollback() }()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var commits atomic.Int64
		producer := f2Async(t, func() error {
			for k := 0; ctx.Err() == nil; k++ {
				if err := f2WritePayload(ctx, s, fmt.Sprintf("bulk commit %d", k)); err != nil {
					if ctx.Err() != nil {
						return nil
					}
					return err
				}
				commits.Add(1)
			}
			return nil
		})
		require.Eventually(t, func() bool { return commits.Load() >= 2 }, time.Second, time.Millisecond)
		// Stop reclaim before it can take the writer. Writers can only wait
		// at the brake while the write gate itself is available.
		require.NoError(t, s.maintenanceGate.LockContext(t.Context()))
		var unlockOnce sync.Once
		releaseLane := func() { unlockOnce.Do(s.maintenanceGate.Unlock) }
		defer releaseLane()
		attempt := f2Async(t, func() walReclaimResult {
			return s.reclaimWALOnce(cfg, ckpt, s.dbPath+"-wal")
		})
		require.Eventually(t, func() bool { return s.walBound.brake.parks.Load() > 0 }, 2*time.Second, time.Millisecond)
		parkedAt := commits.Load()
		probeCtx, cancelProbe := context.WithTimeout(ctx, 50*time.Millisecond)
		err := s.writeMu.LockContext(probeCtx)
		cancelProbe()
		if err == nil {
			s.writeMu.Unlock()
		}
		require.ErrorIs(t, err, context.DeadlineExceeded, "a second producer must wait before taking a free writer gate")
		require.True(t, s.writeMu.TryLock(), "reclaim must not own the writer")
		s.writeMu.Unlock()
		require.Equal(t, parkedAt, commits.Load(), "the bulk producer committed before the brake released it")
		// The parked writer must not keep an overlapping read from getting in.
		other, _ := f2Reader(t, s, query)
		require.NoError(t, other.Rollback())
		require.NoError(t, pin.Rollback())
		releaseLane()
		res := attempt()
		require.Equal(t, walReclaimReset, res.outcome, res.reason)
		require.True(t, res.bulkCompletion)
		require.False(t, res.pauseClosed)
		require.Eventually(t, func() bool { return commits.Load() > parkedAt }, time.Second, time.Millisecond, "parked bulk writer was not released")
		cancel()
		require.NoError(t, producer())
		require.Nil(t, s.writeMu.emergencyAdmit.Load())
		stats := s.WALReclaimStats()
		require.Positive(t, stats.LeaseOverrides)
		require.Positive(t, stats.Resets)
		require.Zero(t, s.walBound.parks.Load())
	})

	t.Run("zero_hold_writer_gate_does_not_lock_out_lease_override", func(t *testing.T) {
		short, pressure := walReclaimWriterWait, walReclaimPressureWriterWait
		walReclaimWriterWait, walReclaimPressureWriterWait = 50*time.Millisecond, 50*time.Millisecond
		t.Cleanup(func() { walReclaimWriterWait, walReclaimPressureWriterWait = short, pressure })
		s, ckpt, cfg := f2BulkFixture(t)
		res := func() walReclaimResult {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			return s.reclaimWALAttempt(cfg, ckpt, s.dbPath+"-wal")
		}()
		require.Equal(t, walReclaimDeferred, res.outcome, res.reason)
		require.Equal(t, "writer_gate", res.reason)
		require.Zero(t, res.writerHold)
		require.True(t, s.leaseOverrideDue(time.Now()))
		require.Nil(t, s.writeMu.emergencyAdmit.Load())
		res = s.reclaimWALAttempt(cfg, ckpt, s.dbPath+"-wal")
		require.Equal(t, walReclaimReset, res.outcome, res.reason)
		require.False(t, s.leaseOverrideDue(time.Now()), "a reset does spend spacing")
	})

	t.Run("bulk_uses_longer_writer_admission_budget", func(t *testing.T) {
		short, pressure := walReclaimWriterWait, walReclaimPressureWriterWait
		walReclaimWriterWait, walReclaimPressureWriterWait = 25*time.Millisecond, time.Second
		t.Cleanup(func() { walReclaimWriterWait, walReclaimPressureWriterWait = short, pressure })
		s, ckpt, cfg := f2BulkFixture(t)
		s.writeMu.Lock()
		var unlockOnce sync.Once
		unlock := func() { unlockOnce.Do(s.writeMu.Unlock) }
		defer unlock()
		attempt := f2Async(t, func() walReclaimResult { return s.reclaimWALAttempt(cfg, ckpt, s.dbPath+"-wal") })
		require.Eventually(t, func() bool { return s.writeMu.reclaimWaiters.Load() > 0 }, time.Second, time.Millisecond)
		time.Sleep(2 * walReclaimWriterWait)
		unlock()
		res := attempt()
		require.Equal(t, walReclaimReset, res.outcome, res.reason)
	})

	t.Run("brake_bypasses_maintenance_edits_standdown_and_canceled_ctx", func(t *testing.T) {
		s, _ := f2CheckpointFixture(t)
		release := s.engageWALReclaimBrake(true, true, false)
		defer release()
		acquire := func(ctx context.Context) error {
			err := s.writeMu.LockContext(ctx)
			if err == nil {
				s.writeMu.Unlock()
			}
			return err
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		parked := f2Async(t, func() error { return acquire(ctx) })
		require.Eventually(t, func() bool { return s.walBound.brake.parks.Load() == 1 }, time.Second, time.Millisecond)
		// A lane owner arriving after the waiter parked must also pass.
		s.maintenanceOtherJobs.Add(1)
		require.NoError(t, parked())
		require.NoError(t, acquire(ctx))
		s.maintenanceOtherJobs.Add(-1)
		require.EqualValues(t, 1, s.walBound.brake.parks.Load())

		endEdit := s.AnnounceWrite()
		defer endEdit()
		require.NoError(t, acquire(ctx))
		require.EqualValues(t, 1, s.walBound.brake.parks.Load())
		s.intentsSince.Store(time.Now().Add(-2 * editIntentStandDownMax).UnixNano())
		refused := f2Async(t, func() error { return acquire(ctx) })
		require.Eventually(t, func() bool { return s.walBound.brake.parks.Load() == 2 }, time.Second, time.Millisecond)
		cancel()
		require.ErrorIs(t, refused(), context.Canceled)
		endEdit()

		endRead := s.AnnounceInteractiveRead()
		defer endRead()
		ctx, cancelRead := context.WithTimeout(t.Context(), time.Second)
		defer cancelRead()
		require.NoError(t, acquire(ctx))
		require.EqualValues(t, 2, s.walBound.brake.parks.Load())
		s.walReclaim.interactive.since.Store(time.Now().Add(-2 * walInteractiveReadStandDownMax).UnixNano())
		blocked := f2Async(t, func() error { return acquire(ctx) })
		require.Eventually(t, func() bool { return s.walBound.brake.parks.Load() == 3 }, time.Second, time.Millisecond)
		cancelRead()
		release()
		require.ErrorIs(t, blocked(), context.Canceled, "cancellation wins against release with a free token")
		endRead()

		previous := walReclaimBrakeMaxPark
		walReclaimBrakeMaxPark = 35 * time.Millisecond
		t.Cleanup(func() { walReclaimBrakeMaxPark = previous })
		start := time.Now()
		bounded := s.engageWALReclaimBrake(true, false, false)
		defer bounded()
		ctx, cancelBounded := context.WithTimeout(t.Context(), time.Second)
		defer cancelBounded()
		require.NoError(t, acquire(ctx))
		require.GreaterOrEqual(t, time.Since(start), walReclaimBrakeMaxPark)
		require.NotNil(t, s.writeMu.emergencyAdmit.Load(), "the park expired before the episode released")
	})
}

func TestLastResortIncompleteBackfillUnsticksWhenPinRetiresWithSlot0ReaderAlive(t *testing.T) {
	s, ckpt := f2CheckpointFixture(t)
	const query = `SELECT payload FROM wal_churn WHERE id = 1`
	// SQLite must update the database before a slot-0 reader can use it
	// without pinning the backfill. Keep a real checkout in the older Go
	// cohort, but don't start its slot-0 snapshot until the copy completes.
	long, err := s.db.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = long.Close() }()
	stmt, err := long.PrepareContext(t.Context(), query)
	require.NoError(t, err)
	require.NoError(t, stmt.Close())
	require.Equal(t, 1, s.readGate.activeCount())
	require.NoError(t, f2WritePayload(t.Context(), s, "first tail"))
	pin, _ := f2Reader(t, s, query)
	defer func() { _ = pin.Rollback() }()
	require.NoError(t, f2WritePayload(t.Context(), s, "second tail"))
	other, _ := f2Reader(t, s, query)
	defer func() { _ = other.Rollback() }()
	first, err := checkpointWALOnceOn(t.Context(), ckpt, "PASSIVE")
	require.ErrorIs(t, err, errSQLiteCheckpointIncomplete)
	require.True(t, first.incomplete())

	copies := make(chan struct{}, 10)
	backfilled, reset := make(chan struct{}), make(chan struct{})
	var resetOnce sync.Once
	allowReset := func() { resetOnce.Do(func() { close(reset) }) }
	defer allowReset()
	walCheckpointResultObserver = func(mode string, _ time.Time, _ time.Duration, result walCheckpointResult, err error) {
		if mode != "PASSIVE" || err != nil {
			return
		}
		if result.incomplete() {
			select {
			case copies <- struct{}{}:
			default:
			}
		} else {
			close(backfilled)
			<-reset
		}
	}
	t.Cleanup(func() { walCheckpointResultObserver = nil })
	cfg := walReclaimConfig{thresholdBytes: 1, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
	result := walReclaimResult{lastResort: true}
	attempt := f2Async(t, func() error { return s.reclaimWALInLane(t.Context(), cfg, ckpt, &result) })
	f2Wait(t, copies, "first held backfill")
	require.NoError(t, other.Rollback())
	f2Wait(t, copies, "retry after non-pinning reader retirement")
	require.NoError(t, pin.Rollback())
	f2Wait(t, backfilled, "complete backfill with the older checkout still admitted")
	slot0, err := long.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = slot0.Rollback() }()
	var before string
	require.NoError(t, slot0.QueryRowContext(t.Context(), query).Scan(&before))
	require.Equal(t, "second tail", before)
	allowReset()
	require.NoError(t, attempt())
	require.True(t, result.openGate)
	require.False(t, result.pauseClosed)
	require.True(t, walLogIsReset(s.dbPath, s.dbPath+"-wal"))
	var after string
	require.NoError(t, slot0.QueryRowContext(t.Context(), query).Scan(&after))
	require.Equal(t, before, after, "reset did not disturb the slot-0 snapshot")
}

func TestWALReclaimHardCapStopsAfterManualCheckpoint(t *testing.T) {
	s, ckpt := f2CheckpointFixture(t)
	growWAL(t, s, 5)
	path := s.dbPath + "-wal"
	size := walFileSize(path)
	cfg := walReclaimConfig{
		thresholdBytes: size / 8, ceilingBytes: size / 2, hardCapBytes: size,
		readerWait: time.Second, truncateBudget: walReclaimTruncateBudget,
	}
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)

	backfilled := make(chan struct{})
	resume := make(chan struct{})
	var firstCopy, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(resume) }) }
	defer release()
	walCheckpointResultObserver = func(mode string, _ time.Time, _ time.Duration, _ walCheckpointResult, err error) {
		if mode == "PASSIVE" && err == nil {
			firstCopy.Do(func() {
				close(backfilled)
				<-resume
			})
		}
	}
	t.Cleanup(func() { walCheckpointResultObserver = nil })
	attempt := f2Async(t, func() walReclaimResult { return s.reclaimWALOnce(cfg, ckpt, path) })
	f2Wait(t, backfilled, "writer-free hard-cap copy")
	require.NoError(t, s.CheckpointWAL())
	require.Zero(t, walFileSize(path), "the manual checkpoint must remove the hard-cap condition")
	release()

	res := attempt()
	require.True(t, res.hardCap, "the attempt must initially run through the busy lane")
	require.False(t, res.brakedEdits, "reclaim must not park edits after the log falls below the cap")
	require.Equal(t, walReclaimSkipped, res.outcome, res.reason)
	require.Zero(t, res.writerHold)
	require.True(t, s.hardCapDue(time.Now()), "no writer admission means no override delay")
}

func TestLastResortIdleStartPromotesToHardCapWhenEditArrivesMidCopy(t *testing.T) {
	for _, name := range []string{"above_mark_at_entry", "crosses_mark_during_copy", "cooldown_keeps_short_pressure_path"} {
		t.Run(name, func(t *testing.T) {
			s, ckpt := f2CheckpointFixture(t)
			growWAL(t, s, 5)
			path := s.dbPath + "-wal"
			initial := walFileSize(path)
			cfg := walReclaimConfig{
				thresholdBytes: initial / 8, ceilingBytes: initial / 2, hardCapBytes: initial,
				readerWait: time.Second, truncateBudget: walReclaimTruncateBudget,
			}
			var pin *sql.Tx
			if name == "crosses_mark_during_copy" {
				cfg.hardCapBytes += 128 << 10
				require.Less(t, initial, walReclaimLastResortBytes(cfg))
				pin, _ = f2Reader(t, s, `SELECT payload FROM wal_churn WHERE id = 1`)
				defer func() { _ = pin.Rollback() }()
			}
			lane := &fakeBuildLane{}
			lane.install(s)
			entered, release := stallReclaimCheckpointSync(t, ckpt)
			var unparkOnce sync.Once
			unpark := func() { unparkOnce.Do(func() { close(release) }) }
			defer unpark()
			defer lane.held.Store(false)
			attempt := f2Async(t, func() walReclaimResult { return s.reclaimWALOnce(cfg, ckpt, path) })
			f2Wait(t, entered, "first writer-free checkpoint sync")
			if name == "crosses_mark_during_copy" {
				s.writeMu.Lock()
				_, err := s.writerDB.ExecContext(t.Context(), `INSERT INTO wal_churn VALUES (5000, zeroblob(?))`, cfg.hardCapBytes)
				s.writeMu.Unlock()
				require.NoError(t, err)
				require.GreaterOrEqual(t, walFileSize(path), walReclaimLastResortBytes(cfg))
				require.NoError(t, pin.Rollback())
			}
			lane.held.Store(true)
			if name == "cooldown_keeps_short_pressure_path" {
				s.walReclaim.cycle.lastHardCap.Store(time.Now().UnixNano())
				s.walReclaim.interactive.lastResortDef.Store(walReclaimInteractiveOverrideAfter)
				defer s.AnnounceInteractiveRead()()
				s.walReclaim.interactive.since.Store(time.Now().Add(-2 * walInteractiveReadStandDownMax).UnixNano())
			}
			unpark()
			res := attempt()
			if name == "cooldown_keeps_short_pressure_path" {
				require.Equal(t, walReclaimDeferred, res.outcome, res.reason)
				require.Equal(t, "interactive_read", res.reason)
				require.False(t, res.interactiveOverride)
				require.Zero(t, res.writerHold)
				require.Equal(t, walReclaimInteractiveOverrideAfter, s.walReclaim.interactive.lastResortDef.Load())
			} else {
				require.True(t, res.lastResort)
				require.True(t, res.hardCap)
				require.EqualValues(t, 1, s.WALReclaimStats().CycleCeilingRuns)
				require.Equal(t, walReclaimReset, res.outcome, res.reason)
				require.True(t, walLogIsReset(s.dbPath, path))
			}
			require.Nil(t, s.writeMu.emergencyAdmit.Load())
		})
	}
}

func TestLastResortClosedGateDrainFallbackBreaksOverlappingReaderStarvation(t *testing.T) {
	for _, mode := range []string{"drains_then_resets", "bulk_completion_never_closes_read_gate", "long_reader_exceeding_drain_reopens_gate_and_names_blocker", "interactive_read_during_drain_classified_as_deferred", "reset_sql_failure_never_closes_gate", "hold_deadline_reopens_during_stalled_reset"} {
		t.Run(mode, func(t *testing.T) {
			s, ckpt := f2CheckpointFixture(t)
			s.walLaneHoldOverride = 650 * time.Millisecond
			cfg := walReclaimConfig{thresholdBytes: 1, ceilingBytes: 1, readerWait: time.Second, drainDeadline: time.Second, truncateBudget: 200 * time.Millisecond}
			if mode == "long_reader_exceeding_drain_reopens_gate_and_names_blocker" {
				cfg.drainDeadline = 180 * time.Millisecond
			}
			const query = `SELECT payload FROM wal_churn WHERE id = 1 /* F2 pin */`
			pin, _ := f2Reader(t, s, query)
			defer func() { _ = pin.Rollback() }()
			if mode != "reset_sql_failure_never_closes_gate" {
				require.NoError(t, f2WritePayload(t.Context(), s, "small pinned tail"))
			} else {
				walResetResultHook = func(err error) error {
					if err != nil {
						return io.ErrUnexpectedEOF
					}
					return nil
				}
				t.Cleanup(func() { walResetResultHook = nil })
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if mode == "bulk_completion_never_closes_read_gate" {
				res := walReclaimResult{bulkCompletion: true}
				err := s.reclaimWALInLane(ctx, cfg, ckpt, &res)
				require.Error(t, err)
				require.False(t, res.pauseClosed)
				require.True(t, res.hasBlocker)
				require.False(t, s.readGate.closed.Load())
				return
			}
			if mode == "reset_sql_failure_never_closes_gate" {
				res := s.reclaimWALOnce(cfg, ckpt, s.dbPath+"-wal")
				require.Equal(t, walReclaimFailed, res.outcome, res.reason)
				require.Contains(t, res.reason, io.ErrUnexpectedEOF.Error())
				require.False(t, res.pauseClosed)
				require.False(t, s.readGate.closed.Load())
				return
			}

			var probeConn *sql.Conn
			if mode == "drains_then_resets" {
				// The pin and both churners can fill a three-slot interactive
				// pool. Reserve the probe from the separate pool sharing the
				// read gate so its deadline measures admission at that gate.
				s.db.SetMaxOpenConns(3)
				var err error
				probeConn, err = s.backgroundDB.Conn(ctx)
				require.NoError(t, err)
				defer func() { _ = probeConn.Close() }()
				readerCtx, stopReaders := context.WithCancel(ctx)
				defer stopReaders()
				for range 2 {
					churn := f2Async(t, func() error { return f2ChurnReaders(readerCtx, s) })
					t.Cleanup(func() { require.NoError(t, churn()) })
				}
				require.Eventually(t, func() bool { return s.readGate.activeCount() > 1 },
					time.Second, time.Millisecond, "a churning reader must overlap the pin")
			}
			resetEntered := make(chan struct{})
			resetRelease := make(chan struct{})
			var releaseOnce sync.Once
			releaseReset := func() { releaseOnce.Do(func() { close(resetRelease) }) }
			if mode == "hold_deadline_reopens_during_stalled_reset" {
				walResetCheckpointConnObserver = func(_ context.Context, _ *sql.Conn) {
					if s.readGate.closed.Load() {
						close(resetEntered)
						<-resetRelease
					}
				}
				t.Cleanup(func() { walResetCheckpointConnObserver = nil })
				defer releaseReset()
			}
			path := s.dbPath + "-wal"
			res := walReclaimResult{lastResort: true}
			var join func() error
			var recorded func() walReclaimResult
			if mode == "long_reader_exceeding_drain_reopens_gate_and_names_blocker" {
				recorded = f2Async(t, func() walReclaimResult { return s.reclaimWALOnce(cfg, ckpt, path) })
			} else {
				join = f2Async(t, func() error { return s.reclaimWALInLane(ctx, cfg, ckpt, &res) })
			}
			require.Eventually(t, s.readGate.closed.Load, 2*time.Second, time.Millisecond, "open hold did not hand over to a reader drain")
			require.True(t, s.writeMu.TryLock(), "the drain must not hold the writer")
			s.writeMu.Unlock()

			switch mode {
			case "drains_then_resets":
				// A second reader overlapping the pin cannot slip through once
				// the gate closes. Its canceled SQL records a real admission wait.
				probeCtx, cancelProbe := context.WithTimeout(ctx, 25*time.Millisecond)
				before := s.readGate.waits.Load()
				var payload string
				err := probeConn.QueryRowContext(probeCtx, query).Scan(&payload)
				cancelProbe()
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Greater(t, s.readGate.waits.Load(), before)
				require.NoError(t, pin.Rollback())
				require.NoError(t, join())
				require.True(t, walLogIsReset(s.dbPath, path))
				require.False(t, res.hasBlocker)
			case "long_reader_exceeding_drain_reopens_gate_and_names_blocker":
				res = recorded()
				require.Equal(t, walReclaimDeferred, res.outcome, res.reason)
				require.True(t, res.hasBlocker)
				require.Equal(t, query, res.blocker.Label)
				require.Zero(t, s.WALReclaimStats().Failures)
			case "interactive_read_during_drain_classified_as_deferred":
				defer s.AnnounceInteractiveRead()()
				err := join()
				require.ErrorIs(t, err, ErrMaintenanceBusy)
				require.ErrorIs(t, err, errWALReclaimInteractiveRead)
				require.Equal(t, "interactive_read", res.reason)
				require.True(t, res.deferredInteractiveRead)
			case "hold_deadline_reopens_during_stalled_reset":
				require.NoError(t, pin.Rollback())
				f2Wait(t, resetEntered, "closed-gate reset")
				// The overall pause still has nearly a second available. The
				// shorter writer credit must independently reopen admission.
				require.Eventually(t, func() bool { return !s.readGate.closed.Load() }, 500*time.Millisecond, time.Millisecond)
				releaseReset()
				require.ErrorIs(t, join(), context.DeadlineExceeded)
			}
			require.True(t, res.pauseClosed)
			require.False(t, res.openGate)
			require.False(t, s.readGate.closed.Load())
			require.LessOrEqual(t, res.pause, cfg.drainDeadline+cfg.truncateBudget+testTimingSlack(100*time.Millisecond))
			require.LessOrEqual(t, res.writerSpent, s.walLaneHoldCap()+testTimingSlack(100*time.Millisecond))
		})
	}
}

func f2ChurnReaders(ctx context.Context, s *Store) error {
	for ctx.Err() == nil {
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		var payload string
		err = tx.QueryRowContext(ctx, `SELECT payload FROM wal_churn WHERE id = 1`).Scan(&payload)
		if err == nil {
			select {
			case <-ctx.Done():
			case <-time.After(40 * time.Millisecond):
			}
		}
		_ = tx.Rollback()
		if err != nil && ctx.Err() == nil {
			return err
		}
	}
	return nil
}

func TestLastResortInteractiveReadStarvationEscapeHatch(t *testing.T) {
	t.Run("consecutive_deferrals_override", func(t *testing.T) {
		s, ckpt := f2CheckpointFixture(t)
		cfg := walReclaimConfig{thresholdBytes: 1, ceilingBytes: 1024, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
		path := s.dbPath + "-wal"
		defer s.AnnounceInteractiveRead()()
		yield := func() {
			t.Helper()
			res := s.reclaimWALOnce(cfg, ckpt, path)
			require.Equal(t, walReclaimDeferred, res.outcome, res.reason)
			require.True(t, res.lastResort)
			require.True(t, res.deferredInteractiveRead)
			require.False(t, res.interactiveOverride)
			require.Equal(t, "interactive_read", res.reason)
			require.Zero(t, res.writerHold)
			require.True(t, s.hardCapDue(time.Now()))
			require.Zero(t, s.WALReclaimStats().Failures)
		}
		for range walReclaimInteractiveOverrideAfter {
			yield()
		}
		res := s.reclaimWALOnce(cfg, ckpt, path)
		require.Equal(t, walReclaimReset, res.outcome, res.reason)
		require.True(t, res.interactiveOverride)
		require.Zero(t, s.walReclaim.interactive.lastResortDef.Load())
		require.True(t, walLogIsReset(s.dbPath, path))
		require.NoError(t, f2WritePayload(t.Context(), s, "regrown above hard cap"))
		for range walReclaimInteractiveOverrideAfter {
			yield() // must yield afresh after the override reset
		}
		require.NoError(t, s.CheckpointWAL())
		_ = s.reclaimWALOnce(cfg, ckpt, path) // observe the external reset below the mark
		require.Zero(t, s.walReclaim.interactive.lastResortDef.Load())
		require.NoError(t, f2WritePayload(t.Context(), s, "new episode after external reset"))
		yield()
	})

	t.Run("continuous_hold_stand_down", func(t *testing.T) {
		s, ckpt := f2CheckpointFixture(t)
		path := s.dbPath + "-wal"
		defer s.AnnounceInteractiveRead()()
		s.walReclaim.interactive.since.Store(time.Now().Add(-2 * walInteractiveReadStandDownMax).UnixNano())
		cfg := walReclaimConfig{thresholdBytes: 1, ceilingBytes: 1024, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
		res := s.reclaimWALOnce(cfg, ckpt, path)
		require.Equal(t, walReclaimReset, res.outcome, res.reason)
		require.True(t, s.walReclaim.interactive.standDownLog.Load())
		require.False(t, res.interactiveOverride, "time alone ended the stand-down")
		require.NoError(t, f2WritePayload(t.Context(), s, "below last resort"))
		cfg.ceilingBytes, cfg.readerWait = 0, 0
		res = s.reclaimWALOnce(cfg, ckpt, path)
		require.Equal(t, walReclaimDeferred, res.outcome, res.reason)
		require.Equal(t, "interactive_read", res.reason)
		engaged, err := s.BeginGenerationBulkLoad(77)
		require.NoError(t, err)
		require.True(t, engaged)
		defer func() { require.NoError(t, s.EndGenerationBulkLoadFor(77)) }()
		cfg.ceilingBytes = walFileSize(path) / 2
		res = s.reclaimWALOnce(cfg, ckpt, path)
		require.True(t, res.bulkCompletion)
		require.False(t, res.lastResort)
		require.Equal(t, walReclaimDeferred, res.outcome, res.reason)
		require.Equal(t, "interactive_read", res.reason)
		require.Zero(t, s.WALReclaimStats().Failures)
	})
}

func TestResolveWALReclaimHardCapEnvOverride(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_CEILING_MB", "")
	const defaultMark = 8 << 30
	for _, tc := range []struct {
		value string
		want  int64
	}{
		{"", defaultMark}, {"0", defaultMark}, {"-1", defaultMark}, {"bad", defaultMark},
		{"4096", 4 << 30}, {"1024", 2 << 30}, {"99999999", 1 << 42},
	} {
		t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_HARD_CAP_MB", tc.value)
		require.Equal(t, tc.want, walReclaimLastResortBytes(resolveWALReclaimConfig()), "override %q", tc.value)
	}
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_HARD_CAP_MB", "4096")
	require.Zero(t, walReclaimLastResortBytes(resolveWALReclaimConfig()))
}

func TestWALReclaimUnshrunkDeadTailUsesLiveBytesForPolicyMarks(t *testing.T) {
	previous := walShrinkInPlaceBytes
	walShrinkInPlaceBytes = 80 << 20
	t.Cleanup(func() { walShrinkInPlaceBytes = previous })
	s, ckpt := f2CheckpointFixture(t)
	const physical = 96 << 20
	makeF2WALDeadTail(t, s, physical)
	require.NoError(t, churnWriteOnce(s, 0))
	live, ok := s.liveWALBytes()
	require.True(t, ok)
	require.Positive(t, live)
	cfg := walReclaimConfig{thresholdBytes: live * 3 / 4, ceilingBytes: live * 3, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
	mark := walReclaimLastResortBytes(cfg)
	require.Less(t, live, walPressureMark(cfg))
	require.Greater(t, int64(physical), mark)
	path := s.dbPath + "-wal"
	t.Run("torn_index", func(t *testing.T) {
		// Copy the real header so the test never modifies SQLite's live -shm.
		var index [96]byte
		require.NoError(t, readWALIndexHeader(s.dbPath, index[:]))
		probe := &Store{storeCore: &storeCore{dbPath: filepath.Join(t.TempDir(), "sample.sqlite")}}
		probe.walShrinkPending.Store(true)
		shm := probe.dbPath + "-shm"
		require.NoError(t, os.WriteFile(shm, index[:], 0o600))
		require.Equal(t, live, probe.walReclaimPolicyBytes(path))

		index[48+8] ^= 1 // change counter differs in the second header
		require.NoError(t, os.WriteFile(shm, index[:], 0o600))
		require.Less(t, probe.walReclaimPolicyBytes(path), mark, "a torn live-size sample cannot qualify the dead tail")
	})

	res := s.reclaimWALOnce(cfg, ckpt, path)
	require.Equal(t, walReclaimReset, res.outcome, res.reason)
	require.False(t, res.pressure || res.hardCap || res.lastResort || res.pauseClosed)
	require.Zero(t, s.walBound.brake.parks.Load())
	require.True(t, s.walShrinkPending.Load())
	require.EqualValues(t, physical, walFileSize(path))
	require.EqualValues(t, physical, s.walReclaim.observedPeak.Load())

	s.stopCheckpointLoop() // isolate the pacer's lane witness from background checkpoints
	var busy atomic.Bool
	busy.Store(true)
	var laneChecks atomic.Int32
	paused := make(chan struct{})
	s.SetBuildLaneBusy(func() bool {
		if laneChecks.Add(1) == 2 {
			close(paused)
		}
		return busy.Load()
	})
	defer busy.Store(false)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	before := s.WALCopyStats()
	pacer := walCopyPacer{store: s, ctx: ctx, hardCapBytes: mark, walPath: path}
	finish := f2Async(t, func() walCopyPacer { pacer.beforeWrite(4096); return pacer })
	f2Wait(t, paused, "pacer waiting for the edit")
	busy.Store(false)
	after := finish()
	require.Positive(t, after.pauses)
	require.False(t, after.overran)
	require.Equal(t, before.PauseCapOverruns, s.WALCopyStats().PauseCapOverruns)
	require.Equal(t, before.WrittenWhileBusyBytes, s.WALCopyStats().WrittenWhileBusyBytes)
}

func TestWALReclaimTornIndexDoesNotEscalate(t *testing.T) {
	for _, owner := range []string{"pending_shrink", "kept_limit", "large_file"} {
		t.Run(owner, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sample.sqlite")
			s := &Store{storeCore: &storeCore{dbPath: path}}
			fileBytes := walShrinkInPlaceBytes
			switch owner {
			case "pending_shrink":
				s.walShrinkPending.Store(true)
				fileBytes = walShrinkInPlaceBytes / 2
			case "kept_limit":
				s.walLimitKept.Store(&walReclaimFrontier{})
				fileBytes = walShrinkInPlaceBytes / 2
				// A nonempty WAL with the receipt's salt keeps the receipt
				// active. A missing file would schedule shrink instead.
				var walHeader [32]byte
				require.NoError(t, os.WriteFile(path+"-wal", walHeader[:], 0o600))
			}
			mark := fileBytes / 2
			var index [136]byte
			index[12] = 1 // isInit
			binary.NativeEndian.PutUint16(index[14:16], 4096)
			binary.NativeEndian.PutUint32(index[16:20], uint32(fileBytes/(4096+walFrameHeaderBytes)))
			copy(index[48:96], index[:48])
			index[48+8] = 1 // the second copy has a different change counter
			require.NoError(t, os.WriteFile(path+"-shm", index[:], 0o600))
			s.walReclaim.interactive.lastResortDef.Store(2)
			size := s.walReclaimPolicyBytesFor(fileBytes)
			require.Less(t, size, mark, "physical bytes alone must not grant an override")
			s.clearLastResortDeferralsBelow(size, mark)
			require.EqualValues(t, 2, s.walReclaim.interactive.lastResortDef.Load(),
				"a torn read must not count as an observed drop below the mark")

			// A later consistent sample may qualify the log again.
			index[48+8] = 0
			require.NoError(t, os.WriteFile(path+"-shm", index[:], 0o600))
			require.GreaterOrEqual(t, s.walReclaimPolicyBytesFor(fileBytes), mark)
		})
	}
}

func TestWALReclaimConvergenceConcurrentRace(t *testing.T) {
	s, ckpt := f2CheckpointFixture(t)
	path := s.dbPath + "-wal"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	cfg := walReclaimConfig{thresholdBytes: 1, ceilingBytes: 1024, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
	started := make(chan struct{})
	var wg sync.WaitGroup
	for _, work := range []func(){
		func() {
			for range 20 {
				release := s.engageWALReclaimBrake(true, true, false)
				s.releaseWALReclaimBrake(nil)
				release()
			}
		},
		func() {
			for range 20 {
				endRead := s.AnnounceInteractiveRead()
				endWrite := s.AnnounceWrite()
				_, stop := s.yieldWALReclaim(ctx, &walReclaimResult{lastResort: true})
				stop()
				stop()
				endWrite()
				endRead()
			}
		},
		func() {
			for range 12 {
				s.liveWALBytes()
				s.walReclaimPolicyBytes(path)
				_, _, _ = s.shrinkWALBounded(ctx, ckpt, cfg.thresholdBytes)
			}
		},
		func() {
			for range 12 {
				_ = f2WritePayload(ctx, s, "concurrent edit")
			}
		},
		func() {
			for range 8 {
				s.reclaimWALAttempt(cfg, ckpt, path)
			}
		},
	} {
		wg.Go(func() { <-started; work() })
	}
	join := f2Async(t, func() struct{} { wg.Wait(); return struct{}{} })
	close(started)
	s.stopCheckpointLoop()
	join()
	require.Nil(t, s.writeMu.emergencyAdmit.Load())
	require.False(t, s.readGate.closed.Load())
	require.Zero(t, s.walReclaim.interactive.active.Load())
	require.NoError(t, f2WritePayload(ctx, s, "writer still usable after shutdown of reclaim"))
}
