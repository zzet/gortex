package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"sync/atomic"
	"time"
)

// The bound on how long edits can keep the log from a reset.
//
// The short holds of a pressure attempt yield to a parked writer and end after
// walReclaimPressureHold. Writers that always queue, or writes landing between
// reads that overlap, can refuse them all; the log then grows and every cleanup
// waiting for a reset stalls. After walReclaimWriterTurnAfter without a reset
// one attempt takes a turn among the writers: a single hold of at most
// walReclaimWriterTurnHold.
//
// A reset needs a complete copy and no reader that uses the log. Nothing is
// written during the hold, so once the copy is complete new readers use the
// database alone and only those already in flight matter. But a reader that
// started before the last commit keeps the copy from completing, and until it
// completes every new reader uses the log too: with the read gate open the turn
// would have to outlast two reads, one after the other. In that case the turn
// therefore closes the gate, and it needs to outlast one.
//
// So a turn resets the log when every read in flight ends, and the last writes
// are copied, within walReclaimWriterTurnHold. Reads that overlap without a gap
// and each last longer than that can still keep the log from a reset: no hold
// shorter than the reads can end them all.
//
// Inside a bulk window a turn runs only for an attempt that may override the
// window's lease. The window's drain and another background writer queue behind
// each other there, so the short holds rarely find the gate without a writer.
// It takes the gate between the window's own transactions. As outside a window,
// edits and other writes queued behind it wait for up to walReclaimWriterTurnHold,
// and new reads wait too while the turn has the read gate closed.
var (
	walReclaimWriterTurnAfter = 10 * time.Second
	walReclaimWriterTurnHold  = 500 * time.Millisecond
)

// walReclaimWriterTurnQuiet bounds how long a turn prepares, holding nothing:
// it waits for a moment without a reader that has already run for half the hold
// and copies the log. A pass that has started may outlast it.
const walReclaimWriterTurnQuiet = 3 * time.Second

// walReclaimStarvation times pressure attempts that ended without a reset.
type walReclaimStarvation struct {
	since, last, turn atomic.Int64 // unix nanos; 0 none
	failed            atomic.Int32 // turns in a row that readers outlasted
}

// note runs once per attempt. Failures further apart than two of the longest
// backoffs belong to separate episodes.
func (w *walReclaimStarvation) note(res *walReclaimResult, now time.Time) {
	switch {
	case res.outcome == walReclaimReset:
		w.since.Store(0)
		w.failed.Store(0)
	case res.pressure && res.outcome == walReclaimDeferred:
		last := w.last.Swap(now.UnixNano())
		if w.since.Load() == 0 || now.Sub(time.Unix(0, last)) > 2*walReclaimPressureBackoffMax {
			w.since.Store(now.UnixNano())
		}
	}
}

// turnDue spaces the turns, further apart (up to four times) while readers
// outlast them: they will likely outlast the next one too.
func (w *walReclaimStarvation) turnDue(now time.Time) bool {
	since := w.since.Load()
	return since != 0 && now.Sub(time.Unix(0, since)) >= walReclaimWriterTurnAfter &&
		now.Sub(time.Unix(0, w.turn.Load())) >= walReclaimWriterTurnAfter<<min(w.failed.Load(), 2)
}

// prepareWriterTurn holds nothing. It waits for a moment without a long read,
// then copies and syncs what the edits have written, so that the hold has only
// the writes since then to copy and the rest of it is left for the reads. A slow
// pass lets more writes in, so it is repeated within the same bound.
func (s *Store) prepareWriterTurn(ctx context.Context, ckptDB *sql.DB, attempt *backgroundCheckpointAttempt) error {
	until := time.Now().Add(walReclaimWriterTurnQuiet)
	for {
		for s.readGate != nil && time.Now().Before(until) && ctx.Err() == nil {
			if r, ok := s.readGate.oldestOlderThan(math.MaxUint64, time.Now()); !ok || r.Age < walReclaimWriterTurnHold/2 {
				break
			}
			time.Sleep(walReclaimYieldPoll)
		}
		started := time.Now()
		if _, err := s.pacedPassive(ctx, ckptDB, attempt); err != nil && !errors.Is(err, errSQLiteCheckpointIncomplete) {
			return err
		}
		if time.Since(started) < walReclaimWriterTurnHold/8 || !time.Now().Before(until) {
			return nil
		}
	}
}

// reclaimWALWriterTurn queues for the writer like any write and resets the log
// under one hold (see above). It yields to interactive reads until the log has
// waited three times walReclaimWriterTurnAfter.
func (s *Store) reclaimWALWriterTurn(ctx context.Context, ckptDB *sql.DB, res *walReclaimResult) (err error) {
	ctx, cancel := context.WithTimeout(ctx, walReclaimLaneBudget)
	defer cancel()
	starved := &s.walReclaim.starvation
	override := res.interactiveOverride
	res.writerTurn = true
	res.interactiveOverride = time.Since(time.Unix(0, starved.since.Load())) >= 3*walReclaimWriterTurnAfter
	defer func() { res.writerTurn, res.interactiveOverride = false, override }()
	res.reason, res.deferredEditBurst, res.deferredInteractiveRead = "", false, false
	if err := s.prepareWriterTurn(ctx, ckptDB, res.attempt); err != nil {
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	if err := s.lockWALReclaimWriter(ctx, res); err != nil {
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	held := time.Now()
	starved.turn.Store(held.UnixNano())
	writer := newWALReclaimWriterCredit(s, held)
	writer.result = res
	defer func() {
		writer.release()
		res.recordWriterCredit(writer, false)
	}()
	if s.bulkConn != nil && !res.pinnedWriterAllowed() {
		res.outcome, res.reason = walReclaimSkipped, "bulk_writer"
		return errWALCheckpointDeferredBulk
	}
	deadline := held.Add(walReclaimWriterTurnHold)
	hctx, hcancel := context.WithDeadline(ctx, deadline)
	defer hcancel()
	hctx, stopYield := s.yieldWALReclaim(hctx, res)
	defer stopYield()
	fail := func(step string, err error) error {
		if step == "readers" {
			starved.failed.Add(1)
		}
		s.walCopy.pressureGiveUps.Add(1)
		res.reason = fmt.Sprintf("writer_turn_%s error=%v", step, err)
		if step != "copy" {
			s.nameOldestReader(res)
		}
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	// The copy hands the writer back if its sync outlasts the hold. The reset
	// cannot, so it runs only once there is nothing left to copy.
	copyTail := func() error {
		_, err := writer.passive(hctx, ctx, ckptDB, time.Until(deadline), res.pinnedWriterAllowed())
		if err == nil && !writer.held {
			err = errWALReclaimReadersInFlight
		}
		return err
	}
	err = copyTail()
	switch {
	case err == nil && s.readGate != nil:
		if _, err := s.readGate.waitOlder(hctx, s.readGate.advance(), deadline); err != nil {
			return fail("readers", err)
		}
	case errors.Is(err, errSQLiteCheckpointIncomplete) && writer.held && s.readGate != nil:
		closed := time.Now()
		reopen, _, err := s.readGate.quiesce(hctx, deadline)
		if err != nil {
			if !errors.Is(err, errReadGateBusy) {
				res.notePauseInterval(closed, time.Now(), time.Time{})
			}
			return fail("readers", err)
		}
		// Reads never wait past the hold, even for a sync that does.
		stopReopen := context.AfterFunc(hctx, reopen)
		defer func() {
			stopReopen()
			reopen()
			res.notePauseInterval(closed, time.Now(), time.Time{})
		}()
		if err := copyTail(); err != nil {
			return fail("copy", err)
		}
	case err != nil:
		return fail("copy", err)
	}
	for {
		result, err := s.resetWALForPressure(hctx)
		if err == nil {
			break
		}
		// A reader the gate no longer counts may hold its lock a moment longer.
		if result.Busy == 0 || hctx.Err() != nil {
			return fail("reset", err)
		}
		time.Sleep(walReclaimYieldPoll)
	}
	res.openGate = !res.pauseClosed
	s.walCopy.pressureLaneResets.Add(1)
	log.Printf("store_sqlite: wal reclaim reset on a writer turn writer_hold=%s", time.Since(held).Round(time.Microsecond))
	return nil
}
