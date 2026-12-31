package indexer

import (
	"context"
	"math"
	"sync"
)

// mutationYieldableQueue prevents a background cycle waiting on another
// checkout from monopolizing its own cycle lock. A source mutation still
// validates the route and disk before it can write. Only the queue wait is
// canceled: after finish returns, an admitted build cannot be interrupted here.
// The caller owns cycleMu until the returned finish function has run.
func (c *CheckoutCoordinator) mutationYieldableQueue(ctx context.Context, priority ViewBuildPriority) (context.Context, func() bool) {
	if priority != ViewBuildBackground {
		return ctx, func() bool { return false }
	}
	queued, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.queuedMutationYield = cancel
	if c.sourceMutations > 0 {
		cancel()
	}
	c.mu.Unlock()
	return queued, func() bool {
		c.mu.Lock()
		c.queuedMutationYield = nil
		yielded := queued.Err() != nil
		c.mu.Unlock()
		cancel()
		return yielded
	}
}

// mutationRouteWaits counts, per checkout, the source mutations waiting for
// the checkout's route. It is kept by checkout rather than on the coordinator
// because a mutation can start waiting before the coordinator is installed.
type mutationRouteWaits struct {
	mu    sync.Mutex
	count map[string]int
}

// BeginMutationRouteWait records that a source mutation cannot start until the
// checkout's route is published. Until the returned function runs, the
// checkout's queued build goes ahead of rebuilds no mutation is waiting for.
func (l *CheckoutLifecycle) BeginMutationRouteWait(checkoutID string) func() {
	if l == nil || checkoutID == "" {
		return func() {}
	}
	w := &l.mutationRouteWaits
	w.mu.Lock()
	if w.count == nil {
		w.count = make(map[string]int)
	}
	w.count[checkoutID]++
	w.mu.Unlock()
	return sync.OnceFunc(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.count[checkoutID]--; w.count[checkoutID] == 0 {
			delete(w.count, checkoutID)
		}
	})
}

// MutationRouteWaiting reports whether a source mutation is waiting for the
// checkout's route.
func (l *CheckoutLifecycle) MutationRouteWaiting(checkoutID string) bool {
	if l == nil {
		return false
	}
	l.mutationRouteWaits.mu.Lock()
	defer l.mutationRouteWaits.mu.Unlock()
	return l.mutationRouteWaits.count[checkoutID] > 0
}

// laneRank is the rank the checkout's cycles carry on the shared build lane
// (ViewBuildGate.AcquireRanked). A ticket is admitted only once its mutation
// is on disk, so by ticket time alone the rebuild of an acknowledged edit
// outranks the build an edit still waits for. Waiting mutations therefore rank
// above every ticket, and in arrival order among themselves.
func (c *CheckoutCoordinator) laneRank() int64 {
	if c.mutationWaiting != nil && c.mutationWaiting() {
		return math.MaxInt64
	}
	return c.ticketDemand.Load()
}

// RouteBuildContended reports whether the checkout is live and its route
// competes with other builds: one holds the build lane and more are queued.
func (l *CheckoutLifecycle) RouteBuildContended(checkoutID string) bool {
	return l != nil && l.hasCoordinator(checkoutID) && l.buildGate().contended()
}

// contended reports whether the lane is held while other builds wait for it.
func (g *ViewBuildGate) contended() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active && len(g.interactive)+len(g.background) > 0
}
