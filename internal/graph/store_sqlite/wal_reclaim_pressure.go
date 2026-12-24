package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// The reclaim under a sustained burst of edits.
//
// The paused copy (wal_copy_pause.go) waits while an edit runs, and the
// reset's writer step waits for a gap between edits. A burst that keeps the
// lane busy most of the time leaves the copy too little time and the reset no
// gap: in one measured run the log grew from 0.7 to 6.3 GB over fifteen minutes
// of back-to-back edits and folds, and reset only when they stopped.
//
// Over the pressure mark (walPressureMark: twice the reclaim threshold,
// 512 MiB by default) with the lane busy, an attempt therefore runs anyway:
//
//   - its copy is not paused by edits but still paced by the copy budget
//     (512 MiB per minute while editing), so its cost to an edit is the
//     budget's;
//   - it converges the backfill until the remainder is under
//     walReclaimPressureSmallFrames, so the writer step has almost nothing
//     left to copy;
//   - the writer step then holds the write gate for at most
//     walReclaimPressureHold (not the general 2 s cap): the last backfill and
//     the reset, nothing else. If that does not finish in time it gives up
//     (counted as a pressure give-up) and the next attempt tries again.
//     A proven slow completed copy with a new tail permits one adaptive
//     completion slice for an urgent attempt only outside edit bursts;
//     its aggregate writer time is still capped by walReclaimMaxWriterHold.
//
// Below the mark nothing changes.

var (
	// walReclaimPressureHold is the ordinary writer step inside a busy lane;
	// proven urgent slow-copy tails may use one bounded adaptive slice only
	// outside edit bursts. Interactive ACK/read-back calls forbid admission.
	walReclaimPressureHold = 50 * time.Millisecond
	// walReclaimPressureWriterWait bounds how long that step queues for the
	// writer.
	walReclaimPressureWriterWait = 3 * time.Second
	// walReclaimPressureRetrySpend ends the retries of one attempt once its
	// holds have used this much writer time.
	walReclaimPressureRetrySpend = 4 * walReclaimPressureHold
	// walReclaimResetHold caps every other hold of the writer the reclaim
	// takes (the last copy and the reset); the wait for readers never holds
	// it.
	walReclaimResetHold = walReclaimPressureHold
	// walIdleResetHook, when set by a test, runs once a reset hold has the
	// write gate. nil in production.
	walIdleResetHook func()
	// walReclaimPressureSmallFrames: the remainder the writer step may copy.
	walReclaimPressureSmallFrames uint32 = 256
	// walPressureOff disables the pressure mode, for the mutation checks
	// that prove it carries the bound. Never set in production.
	walPressureOff = false
	// walPressureResetHook, when a test sets it, runs while the pressure
	// reset holds the writer (a slow reset). nil in production.
	walPressureResetHook func(ctx context.Context)
)

// A writer refused on the log's size asks for the reclaim.
//
// The chain fold stops stepping while the log is over its mark, the sweep
// waits over its mark, and the reclaim itself ran through a busy lane only
// over the pressure mark: between those marks nothing could bring the
// log down during a burst, and the fold made no step for minutes. So a writer
// refused on the log's size requests the reclaim (RequestWALReclaim), and for
// walReclaimRequestWindow after a request, a log over the reclaim threshold is
// reclaimed in a busy lane as it is over the pressure mark: the copy paced by
// the budget and the reset under walReclaimPressureHold.

// walReclaimRequestWindow is how long a request keeps the pressure mode open.
var walReclaimRequestWindow = 30 * time.Second

// RequestWALReclaim asks the reclaim to run through a busy lane: the caller
// was refused on the log's size (a fold step, a retirement slice or chunk).
func (s *Store) RequestWALReclaim() {
	if s.coreless() {
		return
	}
	s.walReclaimRequestedAt.Store(time.Now().UnixNano())
	s.walReclaimNudged.Store(true)
	// Wake the loop now rather than at its next poll (5 s).
	if wake := s.walReclaimWake.Load(); wake != nil {
		select {
		case *wake <- struct{}{}:
		default:
		}
	}
}

// wakeConfirmedDrainWALReclaim retries an existing request when the last
// announcement and its writer hold are both gone. This only wakes the loop;
// the checkpoint still rechecks all existing foreground and reader guards.
func (s *Store) wakeConfirmedDrainWALReclaim() {
	if !s.confirmedDrainWALGap.Load() || s.confirmedDrainWALWaiters.Load() == 0 ||
		s.writeIntents.Load() != 0 || s.writeDemandCause() != nil ||
		s.writeMu.held() || s.walReclaim.interactive.active.Load() != 0 {
		return
	}
	if s.confirmedDrainWALGap.CompareAndSwap(true, false) {
		s.RequestWALReclaim()
	}
}

// walReclaimRequested reports a request inside its window with the log over
// the reclaim threshold.
func (s *Store) walReclaimRequested(now time.Time, size int64, cfg walReclaimConfig) bool {
	return s.walReclaimRequestPending(now) && cfg.thresholdBytes > 0 && size > cfg.thresholdBytes
}

// walReclaimRequestPending reports a request inside its window.
func (s *Store) walReclaimRequestPending(now time.Time) bool {
	if s.coreless() {
		return false
	}
	at := s.walReclaimRequestedAt.Load()
	return at != 0 && now.Sub(time.Unix(0, at)) <= walReclaimRequestWindow
}

// walPressureMark is the log size over which the reclaim runs through a busy
// lane: walPressureMarkFactor x the threshold, capped at the ceiling.
func walPressureMark(cfg walReclaimConfig) int64 {
	if cfg.thresholdBytes > 0 && cfg.ceilingBytes > 0 {
		return min(cfg.ceilingBytes, walPressureMarkFactor*cfg.thresholdBytes)
	}
	return cfg.ceilingBytes
}

// walPressureMarkFactor: the pressure mark is this multiple of the reclaim
// threshold (512 MiB at the default 256 MiB), or the ceiling if that is lower.
// Eight editors write about 25 MiB/s of log, so the file passes the mark by one
// poll (5 s) before the reset.
const walPressureMarkFactor int64 = 2

var errWALPressureHold = errors.New("store_sqlite: wal reclaim: the reset did not fit its hold inside a busy lane")

// walPressureHold is the writer step of a reset inside a busy lane:
// walReclaimPressureHold unless a test has raised it.
func (s *Store) walPressureHold() time.Duration {
	if s.walPressureHoldOverride > 0 {
		return s.walPressureHoldOverride
	}
	return walReclaimPressureHold
}

// reclaimWALPressureReset is the writer step of a pressure attempt: only when
// the backfill is nearly complete, then a short final copy/reset. A proven
// urgent slow-copy tail gets one longer slice under the aggregate two-second
// allowance, rather than repeatedly letting writes overtake the final sync.
func (s *Store) reclaimWALPressureReset(ctx context.Context, ckptDB *sql.DB, res *walReclaimResult) error {
	return s.reclaimWALPressureResetWithDrain(ctx, ckptDB, res, defaultWALReclaimDrainDeadline)
}

func (s *Store) reclaimWALPressureResetWithDrain(ctx context.Context, ckptDB *sql.DB, res *walReclaimResult, drainAllowance time.Duration) error {
	operationCtx, cancel := context.WithTimeout(ctx, walReclaimLaneBudget)
	defer cancel()
	err := s.reclaimWALPressureResetOnce(operationCtx, ckptDB, res, s.walPressureHold(), false)
	if err == nil || operationCtx.Err() != nil {
		return err
	}
	if !res.pressureResetBusy {
		if budget := res.takeAdaptiveWriterBudget(); budget > 0 {
			if block := s.reclaimCompletionCause(ctx, res); block == nil {
				res.reason = ""
				err = s.reclaimWALPressureResetOnce(operationCtx, ckptDB, res, budget, false)
			} else if res.leaseOverride || !s.editBurstActive() {
				return block
			}
		}
	}
	if err != nil && !res.leaseOverride && s.editBurstActive() {
		if err = s.retryWALPressureReset(operationCtx, ckptDB, res, err); err != nil && s.walReclaim.starvation.turnDue(time.Now()) {
			err = s.reclaimWALWriterTurn(ctx, ckptDB, res)
		}
		return err
	}
	if err != nil && operationCtx.Err() == nil && res.pressureResetBusy && s.readGate != nil && !walReclaimSkipQuiescence && drainAllowance > 0 && res.writerSpent < walReclaimMaxWriterHold {
		return s.reclaimWALPressureResetAfterReaderDrain(operationCtx, ckptDB, res, drainAllowance)
	}
	return err
}

// retryWALPressureReset repeats the short hold during an edit burst, where the
// reader drain below is refused because it closes the read gate. A reader that
// started before the copy was complete makes the reset Busy or keeps the copy
// short. Wait for such readers without the writer and with the gate open, copy
// what the edits wrote meanwhile, and try again. The rounds share one bounded
// wait and the aggregate writer credit; every hold still yields to a parked
// writer.
func (s *Store) retryWALPressureReset(ctx context.Context, ckptDB *sql.DB, res *walReclaimResult, err error) error {
	if s.readGate == nil || res.attempt == nil || walReclaimSkipQuiescence {
		return err
	}
	deadline := time.Now().Add(walReclaimPressureWriterWait)
	for err != nil && ctx.Err() == nil && res.outcome != walReclaimSkipped &&
		time.Now().Before(deadline) && res.writerSpent < walReclaimPressureRetrySpend {
		if _, werr := s.readGate.waitOlder(ctx, s.readGate.advance(), deadline); werr != nil {
			return err
		}
		if _, perr := s.pacedPassive(ctx, ckptDB, res.attempt); perr != nil && !errors.Is(perr, errSQLiteCheckpointIncomplete) {
			return err
		}
		res.reason, res.deferredEditBurst, res.deferredInteractiveRead = "", false, false
		if err = s.reclaimWALPressureResetOnce(ctx, ckptDB, res, s.walPressureHold(), false); err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(walReclaimRoundPause):
			}
		}
	}
	return err
}

func (s *Store) reclaimWALPressureResetOnce(ctx context.Context, ckptDB *sql.DB, res *walReclaimResult, budget time.Duration, preemptible bool) error {
	res.pressureResetBusy = false
	// Never the adaptive slice, the hold behind a closed read gate, nor an
	// override of a bulk window's lease.
	res.pressureShortHold = res.pressure && !res.leaseOverride && !preemptible && budget <= walReclaimResetHold
	defer func() { res.pressureShortHold = false }()
	if budget > walReclaimResetHold {
		if err := s.reclaimCompletionCause(ctx, res); err != nil {
			return err
		}
	}
	// What the hold may still copy: half the cap at the rate the convergence
	// measured, and never less than walReclaimPressureSmallFrames.
	allowed := walReclaimPressureSmallFrames
	if c := res.convergence; c != nil && c.rateFramesPerS > 0 {
		allowed = max(allowed, uint32(c.rateFramesPerS*(budget/2).Seconds()))
	}
	// The writer: an edit that holds it keeps it; this queues for it up to
	// walReclaimPressureWriterWait (one edit statement holds the gate for up
	// to about 2.4 s in a burst), then gives up. The hold itself stays
	// walReclaimPressureHold.
	wctx, wcancel := context.WithTimeout(ctx, walReclaimPressureWriterWait)
	var err error
	if budget > walReclaimResetHold {
		err = s.lockWALReclaimCompletion(wctx, res)
	} else {
		err = s.lockWALReclaimWriter(wctx, res)
	}
	wcancel()
	if err != nil {
		if !errors.Is(err, errWALReclaimInteractiveRead) && !errors.Is(err, errWALReclaimEditBurst) && !errors.Is(err, errWALReclaimWriterWaiting) {
			res.reason = "pressure_writer_busy"
		}
		s.walCopy.pressureGiveUps.Add(1)
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	held := time.Now()
	writer := newWALReclaimWriterCredit(s, held)
	writer.result = res
	adaptiveCopy := false
	defer func() {
		writer.release()
		res.recordWriterCredit(writer, adaptiveCopy)
	}()
	if preemptible {
		if demand := s.writeDemandCause(); demand != nil {
			noteWALReclaimDemand(ctx, demand)
			res.reason = "pressure_foreground_writer"
			return demand
		}
	}
	if s.bulkConn != nil && !res.pinnedWriterAllowed() {
		res.outcome, res.reason = walReclaimSkipped, "bulk_writer"
		return errWALCheckpointDeferredBulk
	}
	if budget > s.walPressureHold() && !res.adaptiveFrontierCurrent(s) {
		return errWALReclaimReadersInFlight
	}
	// With the writer held the remainder is final. Ordinary holds require a
	// fitted small tail; a witnessed adaptive copy uses its bounded time credit.
	snap, ok := readWALIndexSnapshot(s.dbPath)
	if !ok {
		res.reason = "pressure_no_wal_index"
		s.walCopy.pressureGiveUps.Add(1)
		return fmt.Errorf("%w: no wal-index", errWALPressureHold)
	}
	if budget <= s.walPressureHold() && snap.MxFrame > snap.NBackfill && snap.MxFrame-snap.NBackfill > allowed {
		res.reason = fmt.Sprintf("pressure_copy_incomplete remainder_frames=%d allowed=%d", snap.MxFrame-snap.NBackfill, allowed)
		s.walCopy.pressureGiveUps.Add(1)
		return errWALPressureHold
	}
	hctx, hcancel := context.WithDeadline(ctx, held.Add(budget))
	defer hcancel()
	hctx, stopHeldYield := s.yieldWALReclaim(hctx, res)
	defer stopHeldYield()
	if hook := walPressureResetHook; hook != nil {
		hook(hctx)
	}
	copyCredit := budget / 2
	if budget > s.walPressureHold() {
		copyCredit = budget - s.walPressureHold()
	}
	if budget > s.walPressureHold() {
		if hctx.Err() != nil {
			return hctx.Err()
		}
		if !res.beginAdaptiveWriterCopy(budget) {
			return errWALReclaimReadersInFlight
		}
		adaptiveCopy = true
	}
	if _, err := writer.passive(hctx, ctx, ckptDB, copyCredit, res.pinnedWriterAllowed()); err != nil && !errors.Is(err, errSQLiteCheckpointIncomplete) {
		res.reason = fmt.Sprintf("pressure_backfill error=%v", err)
		s.walCopy.pressureGiveUps.Add(1)
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	if !writer.held {
		res.reason = "pressure_writer_credit_expired"
		s.walCopy.pressureGiveUps.Add(1)
		return errWALPressureHold
	}
	// Any slow-copy readmission has finished; no own waiter is visible here.
	if err := s.reclaimYieldCause(ctx, res); err != nil {
		return err
	}
	resetCtx := writer.resetContext(hctx)

	if preemptible {
		res.pauseResetStarted = time.Now()
	}
	result, err := s.resetWALForPressure(resetCtx)
	if preemptible && err != nil && errors.Is(context.Cause(resetCtx), errWALReclaimWriterWaiting) {
		noteWALReclaimDemand(ctx, context.Cause(resetCtx))
		err = errWALReclaimWriterWaiting
	}
	res.pressureResetBusy = result.Busy > 0 && errors.Is(err, errSQLiteCheckpointIncomplete)
	if err != nil {
		res.reason = fmt.Sprintf("pressure_reset busy=%d wal_frames=%d checkpointed=%d error=%v", result.Busy, result.WALFrames, result.CheckpointedFrames, err)
		s.walCopy.pressureGiveUps.Add(1)
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	res.openGate = true
	s.walCopy.pressureLaneResets.Add(1)
	log.Printf("store_sqlite: wal reclaim reset inside a busy lane writer_hold=%s", time.Since(held).Round(time.Microsecond))
	return nil
}

// A witnessed busy reset may close admission briefly, without holding the
// writer while existing readers drain. Drain, writer admission and reset all
// share the configured drain allowance; the writer still gets at most its
// existing short credit and remaining aggregate allowance.
func (s *Store) reclaimWALPressureResetAfterReaderDrain(ctx context.Context, ckptDB *sql.DB, res *walReclaimResult, allowance time.Duration) error {
	if err := s.reclaimCompletionCause(ctx, res); err != nil {
		return err
	}
	if demand := s.writeDemandCause(); demand != nil {
		noteWALReclaimDemand(ctx, demand)
		res.reason = "pressure_foreground_writer"
		return demand
	}
	started := time.Now()
	res.pauseResetStarted = time.Time{}
	pauseCtx, cancel := context.WithDeadline(ctx, started.Add(allowance))
	defer cancel()
	yieldCtx, stopYield := s.yieldWALReclaim(pauseCtx, res)
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(stopYield) }
	defer stop()
	reopen, inFlight, err := s.readGate.quiesceReclaim(yieldCtx, started.Add(allowance), s, res)
	if err != nil {
		if !errors.Is(err, errReadGateBusy) {
			res.notePauseInterval(started, time.Now(), time.Time{})
		}
		if errors.Is(context.Cause(yieldCtx), errWALReclaimWriterWaiting) {
			noteWALReclaimDemand(ctx, context.Cause(yieldCtx))
			err = errWALReclaimWriterWaiting
		}
		res.reason = fmt.Sprintf("pressure_reader_drain readers=%d error=%v", inFlight, err)
		return err
	}
	// A slow uninterruptible checkpoint must not extend closed admission.
	var resumeOnce sync.Once
	released := make(chan time.Time, 1)
	resume := func() { resumeOnce.Do(func() { reopen(); released <- time.Now() }) }
	timerJoined := make(chan struct{})
	stopReopen := context.AfterFunc(pauseCtx, func() { resume(); close(timerJoined) })
	defer func() {
		stopped := stopReopen()
		resume()
		if !stopped {
			<-timerJoined
		}
		res.notePauseInterval(started, <-released, res.pauseResetStarted)
	}()
	if err := yieldCtx.Err(); err != nil {
		if errors.Is(context.Cause(yieldCtx), errWALReclaimWriterWaiting) {
			noteWALReclaimDemand(ctx, context.Cause(yieldCtx))
			err = errWALReclaimWriterWaiting
		}
		res.reason = fmt.Sprintf("pressure_reader_drain error=%v", err)
		return err
	}
	if demand := s.writeDemandCause(); demand != nil {
		noteWALReclaimDemand(ctx, demand)
		res.reason = "pressure_foreground_writer"
		return demand
	}
	credit := min(s.walPressureHold(), walReclaimMaxWriterHold-res.writerSpent, time.Until(started.Add(allowance)))
	if credit <= 0 {
		res.reason = "pressure_reader_pause_credit_exhausted"
		return context.DeadlineExceeded
	}
	// Never count our own pending writer admission as a foreground waiter.
	stop()
	res.reason = ""
	return s.reclaimWALPressureResetOnce(pauseCtx, ckptDB, res, credit, true)
}
