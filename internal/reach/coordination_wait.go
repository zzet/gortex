package reach

import (
	"context"
	"time"
)

// CoordinationWait describes one actual lookup admission, separately from
// traversal time. Detached readers report Attempted=false for the mutex.
type CoordinationWait struct {
	Phase     string
	Duration  time.Duration
	Attempted bool
	Acquired  bool
}

type coordinationWaitKey struct{}

// WithCoordinationWaitObserver observes only lookups descended from ctx; it
// retains no process-wide history and changes no gate or locking policy.
func WithCoordinationWaitObserver(ctx context.Context, observer func(CoordinationWait)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, coordinationWaitKey{}, observer)
}

func coordinationWaitObserver(ctx context.Context) func(CoordinationWait) {
	observer, _ := ctx.Value(coordinationWaitKey{}).(func(CoordinationWait))
	return observer
}

type coordinationDeadlineKey struct{}

// WithCoordinationDeadline bounds the coordination waits of lookups descended
// from ctx, the topology gate and the resolver mutex, by deadline. A wait that
// reaches it is seen unacquired by an observer, and the lookup returns a lower
// bound: over a store with detached reads, what the walk finds beside the
// mutation, marked MutationRunning; otherwise nothing. A gate or mutex
// that is free admits even past deadline, and the traversal after admission
// keeps the lookup's own budget, so the deadline only shortens waiting.
func WithCoordinationDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, coordinationDeadlineKey{}, deadline)
}

// coordinationWaitContext is ctx for one coordination wait: bounded by the
// coordination deadline, less reserve, when ctx carries one.
func coordinationWaitContext(ctx context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Value(coordinationDeadlineKey{}).(time.Time); ok {
		return context.WithDeadline(ctx, deadline.Add(-reserve))
	}
	return ctx, func() {}
}

// HeldRetryWait is the end of a lookup's gate wait kept for a second try. An
// edit that rebinds a symbol's callers leaves it without any for a moment, so
// a walk beside a held gate that finds none waits this long and walks again.
const HeldRetryWait = 100 * time.Millisecond

// observedTopologyRead takes the gate of scope within the coordination
// deadline. walkHeld, when set, runs shortly before that deadline if the gate
// is still held; the wait goes on to the deadline only if it reports no rows.
func observedTopologyRead(ctx context.Context, scope []string, walkHeld func() bool) (func(), bool) {
	observer := coordinationWaitObserver(ctx)
	started := time.Now()
	take := func(reserve time.Duration) (func(), bool) {
		waitCtx, cancel := coordinationWaitContext(ctx, reserve)
		defer cancel()
		return beginTopologyRead(waitCtx, scope)
	}
	var release func()
	var ok bool
	if walkHeld == nil {
		release, ok = take(0)
	} else if release, ok = take(HeldRetryWait); !ok && ctx.Err() == nil && !walkHeld() {
		if release, ok = take(0); !ok && ctx.Err() == nil {
			walkHeld()
		}
	}
	if observer != nil {
		observer(CoordinationWait{Phase: "gate_wait", Duration: time.Since(started), Attempted: true, Acquired: ok})
	}
	return release, ok
}

// AwaitMutations waits until no mutation holds or awaits a topology gate, or
// until ctx or its coordination deadline ends, and reports whether it saw that
// moment. A symbol that is missing while a file is being saved may be back by
// then.
func AwaitMutations(ctx context.Context) bool {
	release, ok := observedTopologyRead(ctx, nil, nil)
	if ok {
		release()
	}
	return ok
}
