package indexer

import (
	"context"
	"errors"
	"sync"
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
	done      chan struct{}
}

type byteMutationAttemptKey struct{}

var errByteMutationHandoff = errors.New("indexer: unpublished checkout attempt handed to a byte mutation")

func (a *byteMutationAttempt) interrupt() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.committed && !a.stopped {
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
// interrupts any uncommitted attempt, and returns its completion channel so the
// caller can wait before taking cycleMu.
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
