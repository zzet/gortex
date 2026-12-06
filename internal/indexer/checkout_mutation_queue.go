package indexer

import "context"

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
