package indexer

import (
	"context"
	"slices"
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
	c.laneWaiters[priority] = append(c.laneWaiters[priority], waiter)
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
			queue := c.laneWaiters[priority]
			pos := slices.Index(queue, waiter)
			c.laneWaiters[priority] = slices.Delete(queue, pos, pos+1)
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
	background := c.laneWaiters[repositoryLaneBackground]
	interactive := c.laneWaiters[repositoryLaneInteractive]
	if len(background) == 0 && len(interactive) == 0 {
		c.laneAgedGrant = false
		c.laneBusy.Store(false)
		return
	}
	aged := len(interactive) > 0 && len(background) > 0 && !c.laneAgedGrant &&
		time.Since(background[0].queued) > repositoryLaneAging
	priority := repositoryLaneBackground
	if len(interactive) > 0 && !aged {
		priority = repositoryLaneInteractive
	}
	c.laneAgedGrant = aged
	queue := c.laneWaiters[priority]
	waiter := queue[0]
	queue[0] = nil
	c.laneWaiters[priority] = queue[1:]
	waiter.granted = true
	close(waiter.ready)
}
