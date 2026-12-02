package indexer

import (
	"context"
	"sync"

	"github.com/zzet/gortex/internal/runtimeactivity"
)

// CheckoutCycle.YieldedTo distinguishes a queued view build from pressure
// observed while this holder owned the lane.
const (
	laneYieldedToInteractive = "interactive_build"
	laneYieldedToPressure    = "interactive_pressure"
)

// backgroundLaneYield is one background lane holder's side of cooperative
// preemption (ViewBuildGate.NoteYieldable): it cancels the holder's work
// context when an interactive build starts waiting or shared pressure rises,
// unless the work has already reached its commit point.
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
	mu        sync.Mutex
	cancel    context.CancelFunc
	withdraw  func()
	committed bool
	reason    string
	// next is a rearmed yield sharing this cycle's cancellation context. Old
	// contexts still reach the current commit point through this delegation.
	next *backgroundLaneYield

	stop     chan struct{}
	stopOnce sync.Once
}

type buildCommitPointKey struct{}

// armBackgroundLaneYield arms cooperative preemption for the background work
// holding gate's lane. It returns ctx unchanged and a nil yield (whose methods
// are no-ops) when the gate arms nothing: the holder is interactive, the work
// has already yielded maxViewBuildYields times, or the caller does not hold
// the lane. Otherwise the returned context is canceled for a waiting
// interactive build or shared pressure, and carries the commit point it reaches
// through reachBuildCommitPoint. The caller must call close when its cycle
// ends.
func armBackgroundLaneYield(ctx context.Context, gate *ViewBuildGate, yields int) (context.Context, *backgroundLaneYield) {
	yield, withdraw := gate.NoteYieldable(yields)
	if yield == nil {
		withdraw()
		return ctx, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	y := &backgroundLaneYield{cancel: cancel, withdraw: withdraw, stop: make(chan struct{})}
	y.watch(ctx, gate, yield)
	return context.WithValue(ctx, buildCommitPointKey{}, y), y
}

func (y *backgroundLaneYield) watch(ctx context.Context, gate *ViewBuildGate, yield <-chan struct{}) {
	if ctx.Err() != nil {
		return
	}
	var busy bool
	var rise <-chan struct{}
	select {
	case <-yield: // The gate already has a reason for this arm.
	default:
		busy, rise = runtimeactivity.InteractivePressureRise()
	}
	go func() {
		reason := laneYieldedToPressure
		if !busy {
			select {
			case <-yield:
				reason = "" // Keep the reason recorded under the gate lock.
			case <-rise:
			case <-y.stop:
				return
			case <-ctx.Done():
				return
			}
		}
		if ctx.Err() == nil {
			if accepted := gate.resolveYieldRequest(yield, reason); accepted != "" && ctx.Err() == nil {
				y.fireFor(accepted)
			}
		}
	}()
}

// fire cancels the holder's work, unless it has passed its commit point.
func (y *backgroundLaneYield) fire() { y.fireFor(treeMovedReason) }

func (y *backgroundLaneYield) fireFor(reason string) {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.committed || y.reason != "" {
		return
	}
	y.reason = reason
	y.cancel()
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
	if y.reason != "" {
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

// Yielded reports whether the work was canceled to give the lane up.
func (y *backgroundLaneYield) Yielded() bool {
	return y.yieldReason() != ""
}

func (y *backgroundLaneYield) yieldReason() string {
	if y == nil {
		return ""
	}
	y.mu.Lock()
	defer y.mu.Unlock()
	return y.reason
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
		y.cancel()
	})
}

// rearmBackgroundLaneYield preserves the cycle context: a new ordinary
// fallback's preemption cancels every caller retaining it, while every retained
// commit-point value reaches the newest yield. Cleanup belongs to the cycle.
func rearmBackgroundLaneYield(ctx context.Context, gate *ViewBuildGate, previous *backgroundLaneYield) (*backgroundLaneYield, error) {
	if previous == nil || !previous.commit() {
		return previous, ctx.Err()
	}
	yield, withdraw := gate.NoteYieldable(0)
	if yield == nil {
		withdraw()
		return previous, nil
	}
	next := &backgroundLaneYield{cancel: previous.cancel, withdraw: withdraw, stop: make(chan struct{})}
	previous.mu.Lock()
	previous.next = next
	previous.mu.Unlock()
	next.watch(ctx, gate, yield)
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
	}
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil {
		a.commit()
	}
	// The movement abort of a background build (checkout_motion.go) shares
	// the commit point.
	commitTreeMoveAbort(ctx)
}
