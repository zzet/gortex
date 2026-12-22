package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// The bound on how long edits can keep the log from a reset.
//
// The short holds of a pressure attempt yield to a parked writer and end after
// walReclaimPressureHold. Writers that always queue, or writes landing between
// reads that overlap (a reset needs every reader older than the last write to
// have ended), can refuse them all; the log then grows and every cleanup
// waiting for a reset stalls. After walReclaimWriterTurnAfter without a reset
// one attempt takes a turn among the writers: a single hold of at most
// walReclaimWriterTurnHold, in which nothing is written, so the readers that
// matter can only end. The next turn waits as long again, so writers lose at
// most 2% of their time, and only while starving the reset.
var (
	walReclaimWriterTurnAfter = 10 * time.Second
	walReclaimWriterTurnHold  = 200 * time.Millisecond
)

// walReclaimStarvation times pressure attempts that ended without a reset.
type walReclaimStarvation struct {
	since, last, turn atomic.Int64 // unix nanos; 0 none
}

// note runs once per attempt. Failures further apart than two of the longest
// backoffs belong to separate episodes.
func (w *walReclaimStarvation) note(res *walReclaimResult, now time.Time) {
	switch {
	case res.outcome == walReclaimReset:
		w.since.Store(0)
	case res.pressure && res.outcome == walReclaimDeferred:
		last := w.last.Swap(now.UnixNano())
		if w.since.Load() == 0 || now.Sub(time.Unix(0, last)) > 2*walReclaimPressureBackoffMax {
			w.since.Store(now.UnixNano())
		}
	}
}

func (w *walReclaimStarvation) turnDue(now time.Time) bool {
	since := w.since.Load()
	return since != 0 && now.Sub(time.Unix(0, since)) >= walReclaimWriterTurnAfter &&
		now.Sub(time.Unix(0, w.turn.Load())) >= walReclaimWriterTurnAfter
}

// reclaimWALWriterTurn queues for the writer like any write, copies what is
// left, waits for the readers older than that copy and resets. The read gate
// stays open. Interactive reads still win.
func (s *Store) reclaimWALWriterTurn(ctx context.Context, ckptDB *sql.DB, res *walReclaimResult) error {
	res.writerTurn = true
	defer func() { res.writerTurn = false }()
	res.reason, res.deferredEditBurst, res.deferredInteractiveRead = "", false, false
	wctx, wcancel := context.WithTimeout(ctx, walReclaimPressureWriterWait)
	err := s.lockWALReclaimWriter(wctx, res)
	wcancel()
	if err != nil {
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	held := time.Now()
	s.walReclaim.starvation.turn.Store(held.UnixNano())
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
		s.walCopy.pressureGiveUps.Add(1)
		res.reason = fmt.Sprintf("writer_turn_%s error=%v", step, err)
		return fmt.Errorf("%w: %w", errWALPressureHold, err)
	}
	if _, err := writer.passive(hctx, ctx, ckptDB, walReclaimWriterTurnHold/2, false); err != nil && !errors.Is(err, errSQLiteCheckpointIncomplete) {
		return fail("copy", err)
	}
	if !writer.held {
		return fail("copy", errWALReclaimReadersInFlight)
	}
	resetCtx := writer.resetContext(hctx)
	for {
		if s.readGate != nil {
			if _, err := s.readGate.waitOlder(resetCtx, s.readGate.advance(), deadline); err != nil {
				return fail("readers", err)
			}
		}
		result, err := s.resetWALForPressure(resetCtx)
		if err == nil {
			break
		}
		// A reader the gate no longer counts may hold its lock a moment longer.
		if result.Busy == 0 || resetCtx.Err() != nil || !time.Now().Before(deadline) {
			return fail("reset", err)
		}
		time.Sleep(walReclaimYieldPoll)
	}
	res.openGate = true
	s.walCopy.pressureLaneResets.Add(1)
	log.Printf("store_sqlite: wal reclaim reset on a writer turn writer_hold=%s", time.Since(held).Round(time.Microsecond))
	return nil
}
