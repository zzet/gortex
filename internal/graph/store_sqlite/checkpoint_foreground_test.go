package store_sqlite

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// foregroundCheckpointFixture owns the checkpoint frontier: the periodic loop
// and maintenance lane are stopped, so only the test starts checkpoints.
func foregroundCheckpointFixture(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	s, db := finalBackfillFixture(t)
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	stop := make(chan struct{})
	s.stopCheckpoint = stop
	t.Cleanup(func() { close(stop) })
	s.busyRetryTimeout = 20 * time.Millisecond
	return s, db
}

// standaloneBulkExit closes a standalone bulk window up to its durability
// checkpoint, which finishBulkWindowExit then runs after the pin is released.
func standaloneBulkExit(t *testing.T, s *Store) bulkWindowExit {
	t.Helper()
	s.BeginBulkLoad()
	exit, err := s.flushBulkLocked()
	require.NoError(t, err)
	require.True(t, exit.durabilityCheckpoint)
	require.Nil(t, s.bulkConn, "durability runs after releasing the bulk pin")
	growWAL(t, s, 1)
	return exit
}

// The final TRUNCATE of a standalone bulk window used to race a background
// PASSIVE (or reclaim) pass for the WAL checkpoint lock. While the pass held
// it, every TRUNCATE retry saw SQLITE_BUSY, FlushBulk returned the error and
// the whole bulk index failed. Durability must instead wait for the pass to
// finish, without cancelling it, and then truncate the WAL.
func TestBulkDurabilityCheckpointJoinsBackgroundCheckpoint(t *testing.T) {
	for _, background := range []string{"passive", "reclaim"} {
		t.Run(background, func(t *testing.T) {
			s, db := foregroundCheckpointFixture(t)
			exit := standaloneBulkExit(t, s)
			synctest.Test(t, func(t *testing.T) {
				s.stopCheckpoint = nil
				// Given a store-owned background pass parked inside its sync,
				// still holding the WAL checkpoint lock.
				entered, release := stallReclaimCheckpointSync(t, db)
				var releaseOnce sync.Once
				unpark := func() { releaseOnce.Do(func() { close(release) }) }
				attempt, err := s.beginCheckpointAttempt(checkpointIgnoresCycle, background == "reclaim")
				require.NoError(t, err)
				backgroundDone := make(chan struct{})
				backgroundErr := make(chan error, 1)
				go func() {
					defer close(backgroundDone)
					defer s.finishBackgroundCheckpointAttempt(attempt)
					var err error
					if background == "reclaim" {
						_, err = s.pacedPassive(attempt.ctx, db, attempt)
					} else {
						_, err = checkpointWALOnceOn(attempt.ctx, db, "PASSIVE")
					}
					backgroundErr <- err
				}()
				<-entered

				// When the bulk window's durability checkpoint runs.
				foregroundDone := make(chan struct{})
				foregroundErr := make(chan error, 1)
				go func() {
					defer close(foregroundDone)
					foregroundErr <- s.finishBulkWindowExit(exit)
				}()
				// Let the bubble's fake clock run well past the busy-retry window
				// the TRUNCATE would otherwise exhaust against the held lock.
				time.Sleep(10 * s.busyRetryTimeout)
				synctest.Wait()
				select {
				case <-foregroundDone:
					unpark()
					<-backgroundDone
					t.Fatalf("durability checkpoint returned while a background pass held the WAL: %v", <-foregroundErr)
				default:
				}
				require.NoError(t, attempt.ctx.Err(), "durability must not cancel the background pass")

				// Then it completes once the pass does, and the WAL is truncated.
				unpark()
				<-backgroundDone
				<-foregroundDone
				require.NoError(t, <-backgroundErr, "the background pass must finish normally")
				require.NoError(t, <-foregroundErr)
				require.Zero(t, walFileSize(s.dbPath+"-wal"))
			})
		})
	}
}

// A paced background copy pauses while a writer is announced and, between
// edits, waits for its copy budget. The writer announced here may itself be
// waiting for bulk durability, so a reserved durability checkpoint must end
// both waits instead of sitting behind them (or failing with busy).
func TestBulkDurabilityResumesPausedCheckpointCopy(t *testing.T) {
	for _, phase := range []string{"pause", "budget"} {
		t.Run(phase, func(t *testing.T) {
			s, db := foregroundCheckpointFixture(t)
			setCopyBudget(t, 1<<20, 0, 0)
			t.Setenv("GORTEX_SQLITE_WAL_COPY_BUDGET_MB", "1")
			synctest.Test(t, func(t *testing.T) {
				s.stopCheckpoint = nil
				var attempt *backgroundCheckpointAttempt
				var announceOnce sync.Once
				var unannounce func()
				defer func() {
					if unannounce != nil {
						unannounce()
					}
				}()
				s.SetBuildLaneBusy(func() bool {
					// Announce on the first paced page, after admission while
					// idle, so pacedPassive cannot refuse before it starts.
					if phase == "pause" && attempt != nil && attempt.copy.copying.Load() {
						announceOnce.Do(func() { unannounce = s.AnnounceWrite() })
					}
					return false
				})
				var err error
				attempt, err = s.beginCheckpointAttempt(checkpointYieldsToCycle, true)
				require.NoError(t, err)
				attempt.copy.pausable.Store(true)
				attempt.copy.walPath = s.dbPath + "-wal"
				s.walCopy.sawBusy(time.Now())
				copyDone := make(chan struct{})
				copyErr := make(chan error, 1)
				go func() {
					defer close(copyDone)
					defer s.finishBackgroundCheckpointAttempt(attempt)
					_, err := s.pacedPassive(attempt.ctx, db, attempt)
					copyErr <- err
				}()
				synctest.Wait()
				require.True(t, attempt.copy.copying.Load(), "the copy must be parked in its page pacer")
				if phase == "budget" {
					unannounce = s.AnnounceWrite()
				}
				require.True(t, s.buildLaneBusy(), "the announced writer keeps the copy waiting")

				started := time.Now()
				err = s.checkpointBulkWAL()
				elapsed := time.Since(started)
				unannounce()
				unannounce = nil
				<-copyDone
				require.NoError(t, err)
				require.NoError(t, <-copyErr, "durability must let the pass finish, not interrupt it")
				require.Less(t, elapsed, 50*time.Millisecond, "durability waited out the copy's pause or budget")
				if phase == "pause" {
					require.Positive(t, attempt.copy.pauses)
				}
				require.Zero(t, walFileSize(s.dbPath+"-wal"))
			})
		})
	}
}

// The reservation refuses every background policy (with or without a
// generation lease), serializes durability checkpoints, and is released on
// every exit: success, error, and a cancelled join. A queued waiter that is
// cancelled must not release the current owner's reservation.
func TestBulkDurabilityReservationAdmission(t *testing.T) {
	refusesBackground := func(t *testing.T, s *Store) {
		t.Helper()
		for _, lease := range []generationBulkCheckpointLease{0, 1} {
			s.backgroundCheckpoint.generationLease = lease
			for _, policy := range []checkpointCyclePolicy{checkpointYieldsToCycle, checkpointIgnoresCycle, checkpointOverridesLease, checkpointOverridesLeaseAndCycle} {
				attempt, err := s.beginCheckpointAttempt(policy, true)
				if attempt != nil {
					s.finishBackgroundCheckpointAttempt(attempt)
				}
				require.ErrorIs(t, err, errWALCheckpointInFlight)
			}
		}
		s.backgroundCheckpoint.generationLease = 0
	}
	admitsBackground := func(t *testing.T, s *Store) {
		t.Helper()
		attempt, err := s.beginBackgroundCheckpointAttempt(checkpointIgnoresCycle)
		require.NoError(t, err, "the reservation must be released")
		s.finishBackgroundCheckpointAttempt(attempt)
	}

	t.Run("serialized_and_released_on_error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// A pinned bulk connection makes the TRUNCATE refuse without SQL.
			s := &Store{storeCore: &storeCore{bulkConn: &sql.Conn{}}}
			s.writeMu.Lock()
			first := make(chan error, 1)
			go func() { first <- s.checkpointBulkWAL() }()
			synctest.Wait()
			refusesBackground(t, s)

			second := make(chan error, 1)
			go func() { second <- s.AtGeneration(702).checkpointBulkWAL() }()
			ctx, cancel := context.WithCancel(t.Context())
			cancelled := make(chan error, 1)
			go func() { cancelled <- s.checkpointBulkWALContext(ctx) }()
			synctest.Wait()
			require.EqualValues(t, 2, s.backgroundCheckpoint.foregroundGate.waiting(), "durability checkpoints queue behind the owner")
			cancel()
			synctest.Wait()
			require.ErrorIs(t, <-cancelled, context.Canceled)
			refusesBackground(t, s)

			s.writeMu.Unlock()
			require.ErrorIs(t, <-first, errWALCheckpointDeferredBulk)
			require.ErrorIs(t, <-second, errWALCheckpointDeferredBulk)
			admitsBackground(t, s)
		})
	})

	t.Run("released_on_cancelled_join", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Store{storeCore: &storeCore{}}
			attempt, err := s.beginBackgroundCheckpointAttempt(checkpointIgnoresCycle)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			go func() { result <- s.checkpointBulkWALContext(ctx) }()
			synctest.Wait()
			require.True(t, s.backgroundCheckpoint.foregroundReserved.Load())
			cancel()
			synctest.Wait()
			require.ErrorIs(t, <-result, context.Canceled)
			require.NoError(t, attempt.ctx.Err(), "a cancelled join must not cancel the background pass")
			s.finishBackgroundCheckpointAttempt(attempt)
			admitsBackground(t, s)
		})
	})
}

// The WAL bound parks a foreground writer on a quiet store until a reclaim
// resets the log. The reserved durability TRUNCATE is that reset, and its
// reservation refuses the reclaim, so its own writer admission must not park
// on the bound: it used to wait out the whole park cap, then record a miss
// and switch the bound off for its cool-down. Only the TRUNCATE is exempt:
// another writer still parks, and the TRUNCATE's reset releases it.
func TestBulkDurabilityCheckpointSkipsWALBoundPark(t *testing.T) {
	overBound := func(t *testing.T) (*Store, bulkWindowExit) {
		t.Helper()
		s, _ := openWALBoundStore(t)
		s.BeginBulkLoad()
		exit, err := s.flushBulkLocked()
		require.NoError(t, err)
		require.True(t, exit.durabilityCheckpoint)
		// Grow the log past the bound behind the gate's back, so no write of
		// the fixture itself is admitted (or parked) by the bound.
		for k := 0; s.retirementLogBytes() < 2*int64(walBoundCaseBytes); k++ {
			_, err := s.writerDB.Exec(`UPDATE wal_churn SET payload = randomblob(1024) WHERE id % 16 = ?`, k%16)
			require.NoError(t, err)
		}
		require.True(t, walBoundProbe(s).hookInstalled)
		return s, exit
	}
	noMiss := func(t *testing.T, s *Store, parks int64) {
		t.Helper()
		got := walBoundProbe(s)
		require.Equal(t, parks, got.parks)
		require.Zero(t, got.misses)
		require.Zero(t, s.walBound.cooldown.Load(), "no miss cool-down switches the bound off")
		require.Zero(t, walFileSize(s.dbPath+"-wal"), "the durability TRUNCATE resets the log")
	}

	t.Run("durability_truncate", func(t *testing.T) {
		s, exit := overBound(t)
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			require.NoError(t, s.finishBulkWindowExit(exit))
			require.Less(t, time.Since(started), walBoundMaxPark, "durability parked on the WAL bound")
		})
		noMiss(t, s, 0)
	})

	t.Run("other_writer_still_parks", func(t *testing.T) {
		s, _ := overBound(t)
		synctest.Test(t, func(t *testing.T) {
			require.NoError(t, s.reserveForegroundCheckpoint(t.Context()))
			defer s.releaseForegroundCheckpoint()
			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				if err := s.writeMu.LockContext(t.Context()); err == nil {
					s.writeMu.Unlock()
				}
			}()
			synctest.Wait()
			require.EqualValues(t, 1, walBoundProbe(s).parks, "an ordinary writer must still park during the reservation")
			select {
			case <-writerDone:
				t.Fatal("an ordinary writer bypassed the WAL bound during the reservation")
			default:
			}
			// The marked TRUNCATE passes admission, and its reset releases the
			// parked writer well before the park cap.
			started := time.Now()
			_, err := s.checkpointWALWithContextResult(context.WithValue(t.Context(), durabilityCheckpointKey{}, true))
			require.NoError(t, err)
			<-writerDone
			require.Less(t, time.Since(started), walBoundMaxPark)
		})
		noMiss(t, s, 1)
	})
}
