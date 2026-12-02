package indexer

import (
	"context"
	"time"
)

const repositoryLaneAging = 30 * time.Second

type repositoryLanePriority uint8

const (
	repositoryLaneBackground repositoryLanePriority = iota
	repositoryLaneInteractive
)

type repositoryLaneInteractiveKey struct{}

func withInteractiveRepositoryLane(ctx context.Context) context.Context {
	return context.WithValue(ctx, repositoryLaneInteractiveKey{}, true)
}

func repositoryLanePriorityFor(ctx context.Context, holder OutputMutationEntry) repositoryLanePriority {
	if holder == OutputEntryWatcherPatchGraph && ctx.Value(repositoryLaneInteractiveKey{}) == true {
		return repositoryLaneInteractive
	}
	return repositoryLaneBackground
}

type repositoryLaneWaiter struct {
	ready   chan struct{}
	queued  time.Time
	granted bool // reserved by a returning owner, guarded by the coordinator mutex
	prev    *repositoryLaneWaiter
	next    *repositoryLaneWaiter
}

// repositoryLaneFIFO is guarded by the coordinator mutex. Waiters link
// directly so cancellation can unlink its own entry without scanning.
type repositoryLaneFIFO struct {
	first *repositoryLaneWaiter
	last  *repositoryLaneWaiter
}

func (q *repositoryLaneFIFO) push(w *repositoryLaneWaiter) {
	w.prev = q.last
	if q.last == nil {
		q.first = w
	} else {
		q.last.next = w
	}
	q.last = w
}

func (q *repositoryLaneFIFO) remove(w *repositoryLaneWaiter) {
	if w.prev == nil {
		q.first = w.next
	} else {
		w.prev.next = w.next
	}
	if w.next == nil {
		q.last = w.prev
	} else {
		w.next.prev = w.prev
	}
	w.prev, w.next = nil, nil
}

// enqueueLane moves past batch admission and takes the lane immediately or
// queues a waiter for direct handoff. A nil waiter means admission succeeded.
func (c *repositoryMutationCoordinator) enqueueLane(priority repositoryLanePriority) *repositoryLaneWaiter {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.laneTelemetry.batchWaiting--
	c.laneTelemetry.laneWaiting++
	if c.tryTakeLaneLocked() {
		return nil
	}
	waiter := &repositoryLaneWaiter{ready: make(chan struct{}), queued: time.Now()}
	c.laneWaiters[priority].push(waiter)
	return waiter
}

func (c *repositoryMutationCoordinator) acquireLane(ctx context.Context, priority repositoryLanePriority) error {
	waiter := c.enqueueLane(priority)
	if waiter == nil {
		return nil
	}
	select {
	case <-waiter.ready:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		c.laneTelemetry.laneWaiting--
		if waiter.granted {
			// Cancellation won the select after physical handoff. This
			// reservation has no active tenure and still must be returned.
			c.releaseLaneLocked()
		} else {
			c.laneWaiters[priority].remove(waiter)
		}
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *repositoryMutationCoordinator) tryTakeLaneLocked() bool {
	if c.laneBusy.Load() {
		return false
	}
	c.laneBusy.Store(true)
	return true
}

// handoffLaneLocked picks the next physical owner under the release lock.
// An aged background waiter gets one grant, then queued edits get a turn.
func (c *repositoryMutationCoordinator) handoffLaneLocked() {
	background := c.laneWaiters[repositoryLaneBackground].first
	interactive := c.laneWaiters[repositoryLaneInteractive].first
	if background == nil && interactive == nil {
		c.laneAgedGrant = false
		c.laneBusy.Store(false)
		return
	}
	aged := interactive != nil && background != nil && !c.laneAgedGrant &&
		time.Since(background.queued) > repositoryLaneAging
	priority := repositoryLaneBackground
	if interactive != nil && !aged {
		priority = repositoryLaneInteractive
	}
	c.laneAgedGrant = aged
	queue := &c.laneWaiters[priority]
	waiter := queue.first
	queue.remove(waiter)
	waiter.granted = true
	close(waiter.ready)
}
