package indexer

import (
	"context"
	"errors"
	"sync"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// errBackgroundLaneYield is the cancel cause stamped by backgroundLaneYield
// when a background checkout cycle yields ViewBuildGate to an interactive build.
var errBackgroundLaneYield = errors.New("indexer: background build yielded the lane to an interactive build")

// isBackgroundLaneYieldCancel reports whether ctx was canceled specifically
// because a background cycle yielded the shared build lane.
func isBackgroundLaneYieldCancel(ctx context.Context) bool {
	return ctx != nil && errors.Is(context.Cause(ctx), errBackgroundLaneYield)
}

// laneYieldedToInteractive is the CheckoutCycle.YieldedTo value of a
// background cycle that gave the build lane up to an interactive build.
const laneYieldedToInteractive = "interactive_build"

// backgroundLaneYield is one background lane holder's side of cooperative
// preemption (ViewBuildGate.NoteYieldable): it cancels the holder's work
// context when an interactive build starts waiting for the lane, unless the
// work has already reached its commit point.
//
// The commit point is the instant a build is about to publish. Publication is
// milliseconds, while everything before it is the build, so abandoning there
// wastes the whole build to save almost nothing; and once a generation is
// published the route flip that follows must not be torn by a cancel either.
// Past the commit point the holder runs to the end of its cycle.
//
// fire and commit exclude each other under mu, and fire cancels while holding
// it, so a build that passed commit never sees a cancel from here, and a build
// whose commit lost the race finds its context already canceled.
type backgroundLaneYield struct {
	mu          sync.Mutex
	cancel      context.CancelFunc
	cancelCause context.CancelCauseFunc
	withdraw    func()
	committed   bool
	yielded     bool
	// held: the work finishes the part it is at before it gives way. wanted: an
	// interactive build has asked meanwhile (endLaneHold).
	held, wanted bool
	paused       bool // Set only by the watcher abort while a captured payload is checked.
	// next is a rearmed yield sharing this cycle's cancellation context. Old
	// contexts still reach the current commit point through this delegation.
	next *backgroundLaneYield

	stop     chan struct{}
	stopOnce sync.Once
}

type buildCommitPointKey struct{}

// armBackgroundLaneYield arms cooperative preemption for the background work
// holding gate's lane. It returns ctx unchanged and a nil yield (whose methods
// are no-ops) when the gate arms nothing: the holder is interactive, or the
// caller does not hold the lane. Otherwise the returned context is canceled when
// an interactive build starts waiting, and it carries the commit point a build
// reaches through reachBuildCommitPoint. The caller must call close when its
// cycle ends.
//
// Work that has yielded maxViewBuildYields times, or that got this turn only by
// waiting too long, first finishes a part that a later turn can go on from
// (endLaneHold). Stopped before that, it would start over every time.
func armBackgroundLaneYield(ctx context.Context, gate *ViewBuildGate, yields int) (context.Context, *backgroundLaneYield) {
	held := yields >= maxViewBuildYields
	yield, withdraw := gate.NoteYieldable(0)
	if yield == nil {
		// The first call of a turn won by waiting arms nothing, the second does.
		held = true
		yield, withdraw = gate.NoteYieldable(0)
	}
	if yield == nil {
		withdraw()
		return ctx, nil
	}
	ctx, cancelCause := context.WithCancelCause(ctx)
	y := &backgroundLaneYield{cancelCause: cancelCause, withdraw: withdraw, held: held, stop: make(chan struct{})}
	go func() {
		select {
		case <-yield:
			y.fire()
		case <-y.stop:
		case <-ctx.Done():
		}
	}()
	return context.WithValue(ctx, buildCommitPointKey{}, y), y
}

// withLogWait lets a build under ctx wait for headroom in the write-ahead log
// as long as a startup reconcile does. The wait ends for whoever needs the end
// of the build but may not stop it: an interactive build queued for the lane
// (NoteYieldable), and a mutation of this checkout (holdCommitBuild).
func (c *CheckoutCoordinator) withLogWait(ctx context.Context) context.Context {
	return store_sqlite.WithStartupWALWait(ctx, func() bool {
		return c.gate.interactiveWaiting() || byteMutationWanted(ctx)
	})
}

// fire cancels the holder's work unless its yield is paused or committed. Work
// that is held is canceled when the hold ends.
func (y *backgroundLaneYield) fire() {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.next != nil {
		y.next.fire()
		return
	}
	if y.committed || y.yielded || y.paused {
		return
	}
	if y.held {
		y.wanted = true
		return
	}
	y.stopLocked()
}

func (y *backgroundLaneYield) stopLocked() {
	y.yielded = true
	if y.cancelCause != nil {
		y.cancelCause(errBackgroundLaneYield)
	} else if y.cancel != nil {
		y.cancel()
	}
}

func (y *backgroundLaneYield) following() *backgroundLaneYield {
	y.mu.Lock()
	defer y.mu.Unlock()
	return y.next
}

// hold lets work that has left the lane finish the part it is at once it is back
// (endLaneHold).
func (y *backgroundLaneYield) hold() {
	y.mu.Lock()
	y.held = true
	y.mu.Unlock()
}

// giveUp cancels work that has left the lane, which fire no longer does. Work
// that is back in the lane has a next yield and goes on.
func (y *backgroundLaneYield) giveUp() {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.next == nil && !y.yielded {
		y.stopLocked()
	}
}

// commit marks the commit point: from here the work is not canceled for an
// interactive build. It reports false when the work had already yielded (its
// context is then canceled).
func (y *backgroundLaneYield) commit() bool {
	if y == nil {
		return true
	}
	y.mu.Lock()
	if next := y.next; next != nil {
		y.mu.Unlock()
		return next.commit()
	}
	if y.yielded {
		y.mu.Unlock()
		return false
	}
	already := y.committed
	y.committed = true
	y.mu.Unlock()
	if !already {
		y.withdraw()
	}
	return true
}

// endLaneHold is called by a build that has finished a part which a later turn
// goes on from: from here it gives way again, at once if it was asked to.
func endLaneHold(ctx context.Context) {
	y, _ := ctx.Value(buildCommitPointKey{}).(*backgroundLaneYield)
	for y != nil {
		y.mu.Lock()
		y.held = false
		wanted, next := y.wanted, y.next
		y.mu.Unlock()
		if wanted {
			y.fire()
		}
		y = next
	}
}

// Yielded reports whether the work was canceled to give the lane up.
func (y *backgroundLaneYield) Yielded() bool {
	if y == nil {
		return false
	}
	y.mu.Lock()
	defer y.mu.Unlock()
	return y.yielded
}

// close disarms the yield and releases the derived context. Safe on nil and
// more than once.
func (y *backgroundLaneYield) close() {
	if y == nil {
		return
	}
	y.stopOnce.Do(func() {
		y.mu.Lock()
		next := y.next
		y.mu.Unlock()
		next.close()
		close(y.stop)
		y.withdraw()
		if y.cancelCause != nil {
			y.cancelCause(nil)
		} else if y.cancel != nil {
			y.cancel()
		}
	})
}

// rearmBackgroundLaneYield preserves the cycle context: a new ordinary
// fallback's preemption cancels every caller retaining it, while every retained
// commit-point value reaches the newest yield. Cleanup belongs to the cycle.
// When an interactive build is already waiting it yields before it returns, so
// the caller starts no further work.
func rearmBackgroundLaneYield(ctx context.Context, gate *ViewBuildGate, previous *backgroundLaneYield) (*backgroundLaneYield, error) {
	if previous == nil || !previous.commit() {
		return previous, ctx.Err()
	}
	previous.mu.Lock()
	held := previous.held
	previous.mu.Unlock()
	yield, withdraw := gate.NoteYieldable(0)
	if yield == nil && held {
		yield, withdraw = gate.NoteYieldable(0)
	}
	if yield == nil {
		withdraw()
		return previous, nil
	}
	next := &backgroundLaneYield{
		held:        held,
		cancel:      previous.cancel,
		cancelCause: previous.cancelCause,
		withdraw:    withdraw,
		stop:        make(chan struct{}),
	}
	previous.mu.Lock()
	previous.next = next
	previous.mu.Unlock()
	select {
	case <-yield:
		next.fire()
		return next, ctx.Err()
	default:
	}
	go func() {
		select {
		case <-yield:
			next.fire()
		case <-next.stop:
		case <-ctx.Done():
		}
	}()
	return next, nil
}

// reachBuildCommitPoint is called by a build right before it publishes. For a
// build running under an armed background yield it withdraws the yield, so an
// interactive build arriving from here on waits for the (milliseconds-long)
// publication instead of discarding the build. The caller re-checks ctx after
// it: a yield that won the race has already canceled it.
func reachBuildCommitPoint(ctx context.Context) {
	if ctx == nil {
		return
	}
	if y, _ := ctx.Value(buildCommitPointKey{}).(*backgroundLaneYield); y != nil {
		y.commit()
		// What the same cycle builds after this layer is not held.
		endLaneHold(ctx)
	}
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil {
		a.commit()
	}
	// Close any remaining watcher abort before publishing.
	commitTreeMoveAbort(ctx)
}
