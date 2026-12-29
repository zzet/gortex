package indexer

import (
	"errors"
	"time"

	"go.uber.org/zap"
)

// catchupDrain finishes a parked catch-up (catchup_carry.go) no attempt came
// back for. One goroutine runs while a catch-up is parked.
type catchupDrain struct {
	catchupDrainActive bool          // guarded by Watcher.mu
	catchupDrainWake   chan struct{} // guarded by Watcher.mu; capacity one
	// catchupBudget and catchupForce override the hold limits in tests.
	catchupBudget, catchupForce time.Duration
}

// catchupDrainRecheck is how often the drain looks again while an attempt
// still owns the parked work.
const catchupDrainRecheck = 250 * time.Millisecond

func (w *Watcher) catchupStopped() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *Watcher) newCatchupHold(landing *catchupLanding) *catchupHold {
	hold := &catchupHold{stopped: w.catchupStopped, began: time.Now(), budget: w.catchupBudget, forceAfter: w.catchupForce, newer: w.newerGenerationQueued, landing: landing}
	if hold.budget == 0 {
		hold.budget = catchupHoldBudget
	}
	if hold.forceAfter == 0 {
		hold.forceAfter = catchupForceAfter
	}
	return hold
}

// newerGenerationQueued reports whether an edit of path past generation is
// admitted and not finished. An unticketed patch has no successor to wait for.
func (w *Watcher) newerGenerationQueued(path string, generation uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return generation != 0 && w.pendingGeneration[path] > generation
}

// mutationOverdue reports whether a superseded attempt must apply the file
// anyway. When edits arrive faster than the lane is granted, every attempt is
// superseded before it writes and none would ever land.
func (w *Watcher) mutationOverdue(path string, generation uint64, hold *catchupHold) bool {
	if hold == nil {
		return false
	}
	since, open := w.oldestOpenTicket(path, generation)
	return open && time.Since(since) >= hold.forceAfter
}

// oldestOpenTicket returns when the oldest ticket of path up to generation
// that no landed body covers was issued.
func (w *Watcher) oldestOpenTicket(path string, generation uint64) (since time.Time, open bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for g, waiter := range w.mutationWaiters[path] {
		if g <= generation && !waiter.landed && !waiter.issued.IsZero() && (!open || waiter.issued.Before(since)) {
			since, open = waiter.issued, true
		}
	}
	return since, open
}

// readCoversEdit reports whether read is the file as it stood when the ticket
// of generation, or of a later edit of path, was issued. A read whose file
// changed right after it proves nothing by itself: it may be a half-written
// later save.
func (w *Watcher) readCoversEdit(path string, generation uint64, read fileReadVersion) bool {
	if !read.valid {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for g, waiter := range w.mutationWaiters[path] {
		if g >= generation && sameFileVersion(waiter.enqueued, read.info) {
			return true
		}
	}
	return false
}

// resumeLanding runs one more hold of a landed edit's catch-up.
func (w *Watcher) resumeLanding(idx *Indexer, landing *catchupLanding, hold *catchupHold, fanout *DerivedFanoutCompleteness) error {
	verdict, err, finished := landing.outcome()
	if !finished && idx != landing.idx {
		return errCatchupAbandoned // the repository was untracked and tracked again
	}
	if !finished {
		parked, runErr := idx.resumeCatchup(hold)
		if parked {
			return errCatchupYielded
		}
		if verdict, err, finished = landing.outcome(); !finished {
			err = runErr
		}
	}
	if fanout != nil && err == nil {
		*fanout = verdict
	}
	return err
}

// leaveLanding hands the ticket of a landed edit to its parked catch-up. When
// that already finished it returns the outcome for the attempt to report.
func (w *Watcher) leaveLanding(landing *catchupLanding, fanout *DerivedFanoutCompleteness) (error, bool) {
	w.markLanded(landing, true)
	if landing.detach() {
		w.armCatchupDrain()
		return nil, false
	}
	w.markLanded(landing, false)
	verdict, err, _ := landing.outcome()
	if fanout != nil && err == nil {
		*fanout = verdict
	}
	return err, true
}

// markLanded records whether a parked catch-up owns the landing's ticket.
func (w *Watcher) markLanded(landing *catchupLanding, landed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if waiter, ok := w.mutationWaiters[landing.path][landing.generation]; ok {
		waiter.landed = landed
		w.mutationWaiters[landing.path][landing.generation] = waiter
	}
}

// completeDetachedLanding covers a landed edit's ticket, and older ones of
// its path, once its catch-up finished. The newer edit that detached it keeps
// its own ticket, and repeats a catch-up that failed. It runs outside the
// repository lane.
func (w *Watcher) completeDetachedLanding(landing *catchupLanding, fanout DerivedFanoutCompleteness, err error) {
	if landing.generation == 0 {
		return
	}
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		return // Stop fails the remaining tickets
	}
	w.asyncWork.Add(1)
	w.mu.Unlock()
	go func() {
		defer w.asyncWork.Done()
		w.markLanded(landing, false)
		if err != nil && w.newerGenerationQueued(landing.path, landing.generation) {
			return
		}
		w.completeMutationWaitersObserved(landing.path, landing.generation, err, fanout, false, nil)
	}()
}

// armCatchupDrain makes sure the drain runs and looks at the parked work.
func (w *Watcher) armCatchupDrain() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return // the durable record re-arms the resolve on the next start
	}
	if w.catchupDrainWake == nil {
		w.catchupDrainWake = make(chan struct{}, 1)
	}
	select {
	case w.catchupDrainWake <- struct{}{}:
	default:
	}
	if w.catchupDrainActive {
		return
	}
	w.catchupDrainActive = true
	w.asyncWork.Add(1)
	go w.drainCatchup(w.catchupDrainWake)
}

func (w *Watcher) drainCatchup(wake <-chan struct{}) {
	defer w.asyncWork.Done()
	for {
		wait, more := w.nextCatchupDrain()
		if !more {
			return
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-w.done:
				timer.Stop()
				w.mu.Lock()
				w.catchupDrainActive = false
				w.mu.Unlock()
				return
			case <-wake:
				timer.Stop()
				continue
			case <-timer.C:
				if wait, more = w.nextCatchupDrain(); !more {
					return
				} else if wait > 0 {
					continue
				}
			}
		}
		if err := w.drainCatchupHold(); err != nil && !errors.Is(err, errCatchupYielded) {
			if w.logger != nil && !w.mutationAdmissionStopped() {
				w.logger.Warn("watcher: parked relation catch-up failed", zap.Error(err))
			}
			select {
			case <-w.done:
			case <-time.After(catchupDrainRecheck):
			}
		}
	}
}

// nextCatchupDrain returns how long the parked work may still wait for its
// own attempts, or false (with the drain marked idle) when nothing is parked.
func (w *Watcher) nextCatchupDrain() (time.Duration, bool) {
	idx := w.currentMutationIndexer()
	if idx != nil {
		if idx.catchup.readingCallers() && !w.mutationAdmissionStopped() {
			return catchupDrainRecheck, true
		}
		if since, started, attended, carried := idx.carriedCatchup(w.newerGenerationQueued); carried && !w.mutationAdmissionStopped() {
			due := time.Until(since.Add(w.newCatchupHold(nil).forceAfter))
			switch {
			case !attended:
				return 0, true
			case started || due <= 0:
				// An attached attempt or a newer edit normally continues it.
				// Past the bound the drain also queues.
				if due <= 0 {
					return 0, true
				}
				return min(due, catchupDrainRecheck), true
			default:
				return due, true
			}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopping {
		select {
		case <-w.catchupDrainWake:
			// Work was parked after the look above.
			return time.Millisecond, true
		default:
		}
	}
	w.catchupDrainActive = false
	return 0, false
}

func (w *Watcher) drainCatchupHold() (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicErr, ok := watcherStoragePanicError("relation catch-up", recovered)
			if !ok {
				panic(recovered)
			}
			err = panicErr
		}
	}()
	ctx, cancel := w.mutationLaneContext()
	defer cancel()
	if idx := w.currentMutationIndexer(); idx != nil && w.toolWaitsForCatchup(idx) {
		ctx = withInteractiveRepositoryLane(ctx)
	}
	return w.indexer.coordinateRepositoryMutation(ctx, OutputEntryWatcherPatchGraph, func() error {
		idx := w.currentMutationIndexer()
		if idx == nil {
			return errWatcherIndexerMissing
		}
		parked, err := idx.resumeCatchup(w.newCatchupHold(nil))
		if parked {
			return errCatchupYielded
		}
		return err
	})
}

// toolWaitsForCatchup reports whether an MCP edit ticket waits on a landed
// body of the parked catch-up.
func (w *Watcher) toolWaitsForCatchup(idx *Indexer) bool {
	idx.catchup.mu.Lock()
	var landed []*catchupLanding
	if work := idx.catchup.workLocked(); work != nil {
		landed = append(landed, work.landed...)
	}
	idx.catchup.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, landing := range landed {
		if w.toolWaiterAtOrBelowLocked(landing.path, landing.generation) {
			return true
		}
	}
	return false
}
