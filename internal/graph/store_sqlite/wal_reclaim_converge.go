package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Converging the backfill before the writer is taken.
//
// The reclaim's writer step has walReclaimMaxWriterHold for its final
// backfill and the TRUNCATE. On a big log under a continuous write stream the
// frames written while the writer-free PASSIVE ran are more than that slice
// can copy, so the capped backfill ran out of time on every attempt and the
// log grew without bound (the 2026-09-25 crash window: six attempts, all
// `backfill_failed … deadline exceeded`, 549 MB to 2.05 GB). So before the
// writer is taken the reclaim runs writer-free PASSIVE passes back to back,
// measuring the copy rate of each, until the remainder (frames not yet
// backfilled) would copy inside walReclaimConvergeSlice at that rate. Each
// pass only has to copy what the stream wrote during the previous one, so the
// remainder shrinks geometrically as long as the copy outruns the writes. The
// passes are bounded; a pass that copies nothing (a reader's mark holds the
// backfill) ends them, since another would not do better.

// Vars, not consts, only so the in-package cases can change them; production
// never assigns them.
var (
	// walReclaimConvergeMaxPasses bounds the writer-free passes of one
	// attempt.
	walReclaimConvergeMaxPasses = 12
	// walReclaimConvergeSlice is the part of the writer hold the final
	// backfill is planned for. A quarter of the cap: between the last pass and
	// the writer the stream keeps writing (the write-gate wait alone can be a
	// second), the copy rate under the writer is not the pass's, and the
	// reset needs the rest.
	walReclaimConvergeSlice = walReclaimMaxWriterHold / 4
	// walReclaimConvergeSmallFrames: a remainder this small goes to the
	// writer step without a measured rate.
	walReclaimConvergeSmallFrames uint32 = 1024
	// walReclaimSkipConverge disables the passes for the mutation check that
	// proves they carry the continuous-stream case. Never set in production.
	walReclaimSkipConverge = false
)

// walReclaimConvergence is what the passes did, for the attempt's log line.
type walReclaimConvergence struct {
	passes          int
	copiedFrames    int64
	remainderFrames int64
	frameBytes      int64
	rateFramesPerS  float64
	elapsed         time.Duration
	stop            string              // fits | small | slow_tail_plateau | no_progress | max_passes | cancelled | error
	slowTail        *walReclaimSlowTail // completed same-WAL writer-free copy with a newly appended tail
}

func (c walReclaimConvergence) String() string {
	return fmt.Sprintf("converge_passes=%d converge_stop=%s copied_bytes=%d remainder_bytes=%d copy_rate_mb_s=%.1f converge_elapsed=%s",
		c.passes, c.stop, c.copiedFrames*c.frameBytes, c.remainderFrames*c.frameBytes,
		c.rateFramesPerS*float64(c.frameBytes)/(1<<20), c.elapsed.Round(time.Millisecond))
}

// convergeBackfill runs the writer-free passes. It holds nothing but the
// checkpoint connection; ctx is the attempt's (shutdown, a bulk window or an
// edit cycle cancel it).
func (s *Store) convergeBackfill(ctx context.Context, ckptDB *sql.DB) walReclaimConvergence {
	return s.convergeBackfillPaced(ctx, ckptDB, nil)
}

// convergeBackfillPaced is convergeBackfill with the attempt's paced passes.
func (s *Store) convergeBackfillPaced(ctx context.Context, ckptDB *sql.DB, attempt *backgroundCheckpointAttempt) walReclaimConvergence {
	return s.convergeBackfillPacedWithSmallRemainder(ctx, ckptDB, attempt, convergeSmallFor(attempt))
}

// The admitted bulk-completion caller uses the existing smaller pressure
// fallback for an unmeasured tail. Measured-rate admission and all time budgets
// remain identical; ordinary callers retain their existing fallback.
func (s *Store) convergeBackfillPacedWithSmallRemainder(ctx context.Context, ckptDB *sql.DB, attempt *backgroundCheckpointAttempt, smallFrames uint32) walReclaimConvergence {
	started := time.Now()
	mark := readWALWriteMark(s.dbPath)
	conv := walReclaimConvergence{frameBytes: int64(mark.PageSize) + 24}
	if mark.PageSize == 0 {
		conv.frameBytes = 4096 + 24
	}
	for {
		conv.elapsed = time.Since(started)
		snap, ok := readWALIndexSnapshot(s.dbPath)
		if !ok {
			conv.stop = "error"
			return conv
		}
		remainder := uint32(0)
		if snap.MxFrame > snap.NBackfill {
			remainder = snap.MxFrame - snap.NBackfill
		}
		conv.remainderFrames = int64(remainder)
		switch {
		case remainder <= smallFrames:
			conv.stop = "small"
			return conv
		case conv.rateFramesPerS > 0 && float64(remainder)/conv.rateFramesPerS <= convergeSliceFor(attempt).Seconds():
			conv.stop = "fits"
			return conv
		case walReclaimSkipConverge || conv.passes >= walReclaimConvergeMaxPasses:
			conv.stop = "max_passes"
			return conv
		case ctx.Err() != nil:
			conv.stop = "cancelled"
			return conv
		}
		before, beforeOK := readWALReclaimFrontier(s.dbPath)
		slowTailPlateau := false
		var waitedBefore time.Duration
		if attempt != nil && attempt.copy != nil {
			waitedBefore = attempt.copy.pauseNs + attempt.copy.budgetNs
		}
		passStart := time.Now()
		result, err := s.pacedPassive(ctx, ckptDB, attempt)
		took := time.Since(passStart)
		if attempt != nil && attempt.copy != nil {
			// Time paused for an edit or waiting for budget is not copy time.
			took -= attempt.copy.pauseNs + attempt.copy.budgetNs - waitedBefore
		}
		// A slow writer-free copy can finish its admitted frontier while new
		// writes leave a tail too large for an ordinary short reset. Preserve
		// that positive proof for the same existing one-shot adaptive credit;
		// incomplete/cancelled copies and changed WAL identities earn none.
		if ctx.Err() == nil && err == nil && beforeOK && took > walReclaimResetHold && result.WALFrames > 0 && result.CheckpointedFrames == result.WALFrames && uint32(result.CheckpointedFrames) >= before.mx {
			if after, afterOK := readWALReclaimFrontier(s.dbPath); afterOK && before.salt == after.salt && after.backfill >= before.mx && after.mx > after.backfill {
				conv.slowTail = &walReclaimSlowTail{salt: after.salt, copyElapsed: took, covered: before.mx}
				// Under pressure, a completed slow pass whose new tail does not
				// shrink has disproved this pass's geometric convergence premise.
				// Hand the positive same-WAL proof to the existing single adaptive
				// writer step instead of spending the operation lifetime repeating
				// writer-free copies. Admission and aggregate credit remain guarded.
				slowTailPlateau = attempt != nil && attempt.copy != nil && attempt.copy.pressure && before.mx > before.backfill && after.mx-after.backfill > smallFrames && after.mx-after.backfill >= before.mx-before.backfill
				if slowTailPlateau {
					conv.remainderFrames = int64(after.mx - after.backfill)
				}
			}
		}
		conv.passes++
		if err != nil && !errors.Is(err, errSQLiteCheckpointIncomplete) {
			if ctx.Err() != nil || errors.Is(err, errWALCheckpointYieldedToCycle) {
				conv.stop = "cancelled"
			} else {
				conv.stop = "error"
			}
			return conv
		}
		copied := int64(result.CheckpointedFrames) - int64(snap.NBackfill)
		if int64(result.WALFrames) < int64(snap.MxFrame) {
			// The log was reset under us (another connection's TRUNCATE):
			// whatever is left is new.
			copied = int64(result.CheckpointedFrames)
		}
		if copied <= 0 {
			conv.stop = "no_progress"
			return conv
		}
		conv.copiedFrames += copied
		if took > 0 {
			conv.rateFramesPerS = float64(copied) / took.Seconds()
		}
		if slowTailPlateau {
			conv.stop = "slow_tail_plateau"
			conv.elapsed = time.Since(started)
			return conv
		}
	}
}

// convergenceSuffix renders the passes for the attempt's log line ("" when
// they did not run).
func (r walReclaimResult) convergenceSuffix() string {
	if r.convergence == nil {
		return ""
	}
	return " " + r.convergence.String()
}

// walReclaimLeaseOverrideSpacing spaces bulk lease overrides from writer
// admission. A refusal before admission or a cheap one after it
// does not spend it, until the cheap ones together held the writer for one
// short hold (spendLeaseOverride). A var only so the in-package cases can
// shorten it.
var walReclaimLeaseOverrideSpacing = 30 * time.Second

// leaseOverrideDue reports whether a bulk-window override may run now.
func (s *Store) leaseOverrideDue(now time.Time) bool {
	last := s.walReclaim.cycle.lastLeaseOverride.Load()
	return last == 0 || now.Sub(time.Unix(0, last)) >= walReclaimLeaseOverrideSpacing
}

// convergeSliceFor is the writer-step time the remainder is planned for: a
// pressure attempt's reset holds the writer at most walReclaimPressureHold, of
// which the copy gets half.
func convergeSliceFor(attempt *backgroundCheckpointAttempt) time.Duration {
	if attempt != nil && attempt.copy != nil && attempt.copy.pressure {
		return walReclaimPressureHold / 2
	}
	return walReclaimConvergeSlice
}

// convergeSmallFor is the remainder handed to the writer step without a
// measured rate: a pressure attempt's short hold takes less.
func convergeSmallFor(attempt *backgroundCheckpointAttempt) uint32 {
	if attempt != nil && attempt.copy != nil && attempt.copy.pressure {
		return walReclaimPressureSmallFrames
	}
	return walReclaimConvergeSmallFrames
}
