package indexer

import (
	"context"
	"errors"
	"sync"
	"time"
)

// byteMutationAttempt belongs to one coordinator cycle, including its preflight
// and gate queue. The first payload publication commits the entire cycle, even
// when it subsequently builds a dirty layer. It never cancels a refresh ticket.
type byteMutationAttempt struct {
	mu        sync.Mutex
	parent    context.Context
	ctx       context.Context
	cancel    context.CancelCauseFunc
	committed bool
	stopped   bool
	// held: the build runs on although a mutation waits (holdByteMutation,
	// holdCommitBuild). wanted: a mutation waits for this attempt.
	held, wanted bool
	// overdue closes when a commit build has been held for commitBuildWait.
	overdue chan struct{}
	done    chan struct{}
}

type byteMutationAttemptKey struct{}

var errByteMutationHandoff = errors.New("indexer: unpublished checkout attempt handed to a byte mutation")

func (a *byteMutationAttempt) interrupt() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.wanted = true
	a.yieldLocked()
}
func (a *byteMutationAttempt) yieldLocked() {
	if a.wanted && !a.held && !a.committed && !a.stopped {
		a.cancel(errByteMutationHandoff)
	}
}
func (a *byteMutationAttempt) commit() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() == nil {
		a.committed = true
	}
}
func (a *byteMutationAttempt) outcome(out CheckoutCycle) CheckoutCycle {
	if errors.Is(out.Err, context.Canceled) && context.Cause(a.ctx) == errByteMutationHandoff {
		if err := a.parent.Err(); err != nil {
			out.Err = err
			return out
		}
		out.Err = nil
		out.Rescheduled = true
		out.YieldedTo = "byte_mutation"
	}
	return out
}

func (c *CheckoutCoordinator) beginByteMutationAttempt(ctx context.Context) (context.Context, func(), bool) {
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	if c.byteDemand > 0 {
		return ctx, func() {}, false
	}
	child, cancel := context.WithCancelCause(ctx)
	a := &byteMutationAttempt{parent: ctx, ctx: child, cancel: cancel, done: make(chan struct{})}
	c.byteAttempt = a
	return context.WithValue(child, byteMutationAttemptKey{}, a), func() {
		c.byteMu.Lock()
		a.mu.Lock()
		a.stopped = true
		a.mu.Unlock()
		if c.byteAttempt == a {
			c.byteAttempt = nil
		}
		c.byteMu.Unlock()
		cancel(nil)
		close(a.done)
	}, true
}

// acquirePhysicalDemand claims cycleMu immediately when the coordinator is idle
// with no active byte attempt or demand. Otherwise it increments byteDemand,
// interrupts any uncommitted attempt (one held by holdByteMutation finishes
// first), and returns its completion channel so the caller can wait before
// taking cycleMu.
func (c *CheckoutCoordinator) acquirePhysicalDemand() (idle bool, attemptDone <-chan struct{}) {
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	if c.byteAttempt == nil && c.byteDemand == 0 && c.cycleMu.TryLock() {
		return true, nil
	}
	c.byteDemand++
	if c.byteAttempt != nil {
		c.byteAttempt.interrupt()
		attemptDone = c.byteAttempt.done
	}
	return false, attemptDone
}

// decrementByteDemand releases one busy physical-mutation demand reservation
// without touching cycleMu, so callers can decrement before unlocking cycleMu.
func (c *CheckoutCoordinator) decrementByteDemand() int {
	c.byteMu.Lock()
	c.byteDemand--
	remaining := c.byteDemand
	c.byteMu.Unlock()
	return remaining
}

// wakeAfterPhysicalDemand resumes coordinator work once the last busy physical
// demand reservation releases cycleMu.
func (c *CheckoutCoordinator) wakeAfterPhysicalDemand(refreshQueued bool) {
	if refreshQueued || c.checkoutRefreshHighWater() > 0 {
		c.SignalDemand("physical mutation released; serve waiting refresh tickets")
		return
	}
	c.Signal("physical mutation released; resume deferred checkout work")
}

// holdByteMutation keeps a mutation from canceling the build while hold is
// true. A working-tree delta does not look at its context inside the pass, so
// the mutation waits for the pass either way: canceled, the finished build
// would be thrown away, and a stream of saves would leave none to publish. The
// end of the hold lets a mutation that waits go first.
func holdByteMutation(ctx context.Context, hold bool) error {
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil {
		a.mu.Lock()
		a.held = hold
		a.yieldLocked()
		a.mu.Unlock()
	}
	return ctx.Err()
}

// commitBuildWait is how long mutations wait for a commit build that they may
// not stop. It leaves time for the working-tree build before a request ends.
var commitBuildWait = 30 * time.Second

// holdCommitBuild holds the build of a commit layer until release is called.
// After a branch switch that build can take minutes: once it has been held for
// commitBuildWait, mutations are refused instead of waiting for its end.
func holdCommitBuild(ctx context.Context) (release func()) {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	if a == nil {
		return func() {}
	}
	overdue := make(chan struct{})
	timer := time.AfterFunc(commitBuildWait, func() { close(overdue) })
	a.mu.Lock()
	a.held, a.overdue = true, overdue
	a.mu.Unlock()
	return func() {
		timer.Stop()
		a.mu.Lock()
		a.held, a.overdue = false, nil
		a.yieldLocked()
		a.mu.Unlock()
	}
}

// overdueCommitBuild is closed when a mutation should no longer wait for the
// running attempt; nil, which never is, without a held commit build.
func (c *CheckoutCoordinator) overdueCommitBuild() <-chan struct{} {
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	a := c.byteAttempt
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.overdue
}

// byteMutationWanted reports that a mutation has asked for the attempt that ctx
// belongs to, also when it has been refused meanwhile: it will come back.
func byteMutationWanted(ctx context.Context) bool {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.wanted
}

// openToByteMutation suspends a hold for a stage that does stop when it is
// canceled; resume restores the hold after it. waiting reports a mutation that
// waits already: the hold stays, and the caller skips the stage.
func openToByteMutation(ctx context.Context) (waiting bool, resume func()) {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	if a == nil {
		return false, func() {}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case !a.held:
		return false, func() {}
	case a.wanted:
		return true, func() {}
	}
	a.held = false
	return false, func() { _ = holdByteMutation(ctx, true) }
}

func byteMutationOwnCancellation(ctx context.Context, err error) bool {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	return a != nil && errors.Is(err, context.Canceled) && context.Cause(a.ctx) == errByteMutationHandoff
}
func byteMutationCycleOutcome(ctx context.Context, out CheckoutCycle) CheckoutCycle {
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil {
		return a.outcome(out)
	}
	return out
}
