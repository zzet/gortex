package indexer

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// repositoryLaneAging is how long the oldest queued background waiter may be
// passed over by interactive ones before it is granted the lane once.
const repositoryLaneAging = 30 * time.Second

// repositoryLanePriority is the admission class of a repository lane waiter.
// It is decided by the producer of the work, never from the holder name
// alone: the same watcher patch is interactive for an edit's ticket and
// background for an external file event.
type repositoryLanePriority uint8

const (
	repositoryLaneBackground repositoryLanePriority = iota
	repositoryLaneInteractive
	repositoryLanePriorities
)

// metricClass is the lane_class label of a tenure admitted at p.
func (p repositoryLanePriority) metricClass() string {
	if p == repositoryLaneInteractive {
		return viewmetrics.LaneClassInteractive
	}
	return viewmetrics.LaneClassBackground
}

type repositoryLaneInteractiveKey struct{}

// withInteractiveRepositoryLane marks ctx as carrying work an edit is waiting
// for: a point patch of a generation an MCP edit ticket owns, or a coalesced
// set that includes one.
func withInteractiveRepositoryLane(ctx context.Context) context.Context {
	return context.WithValue(ctx, repositoryLaneInteractiveKey{}, true)
}

// repositoryLanePriorityFor is the admission class of a runExclusiveMode
// caller. Only the watcher point patch can be interactive, and only when its
// producer marked the context.
func repositoryLanePriorityFor(ctx context.Context, holder OutputMutationEntry) repositoryLanePriority {
	if holder == OutputEntryWatcherPatchGraph && ctx.Value(repositoryLaneInteractiveKey{}) == true {
		return repositoryLaneInteractive
	}
	return repositoryLaneBackground
}

// repositoryLaneWaiter is one caller queued for a busy lane. Its fields are
// guarded by the coordinator's mu.
type repositoryLaneWaiter struct {
	ready    chan struct{}
	priority repositoryLanePriority
	queued   time.Time
	// granted is set when a releasing owner hands the lane to this waiter.
	// From then on the waiter owns the lane even if it has not woken yet.
	granted    bool
	prev, next *repositoryLaneWaiter
}

// repositoryLaneFIFO is an intrusive queue, so a cancelled waiter unlinks
// itself in O(1). It is guarded by the coordinator's mu.
type repositoryLaneFIFO struct {
	first, last *repositoryLaneWaiter
}

func (q *repositoryLaneFIFO) push(w *repositoryLaneWaiter) {
	w.prev, w.next = q.last, nil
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

// enqueueLaneLocked takes the lane when it is free, returning nil, or queues
// a waiter for a direct handoff. An uncontended acquire allocates nothing.
// c.mu is held.
func (c *repositoryMutationCoordinator) enqueueLaneLocked(priority repositoryLanePriority) *repositoryLaneWaiter {
	if !c.laneBusy {
		c.laneBusy = true
		return nil
	}
	waiter := &repositoryLaneWaiter{ready: make(chan struct{}), priority: priority, queued: time.Now()}
	c.laneQueues[priority].push(waiter)
	return waiter
}

// editQueued reports an edit waiting for the lane, or a source edit whose
// drain has not started yet (it may still wait for a topology batch).
func (c *repositoryMutationCoordinator) editQueued() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sourceEditPending || c.laneQueues[repositoryLaneInteractive].first != nil
}

// acquireLane takes the lane for a caller already counted as waiting for it,
// or returns ctx's error having taken nothing. A grant that races the
// cancellation is handed on exactly once.
func (c *repositoryMutationCoordinator) acquireLane(ctx context.Context, priority repositoryLanePriority) error {
	c.mu.Lock()
	waiter := c.enqueueLaneLocked(priority)
	c.mu.Unlock()
	if waiter == nil {
		return nil
	}
	select {
	case <-waiter.ready:
		return nil
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.abandonLaneWaiterLocked(waiter)
	return ctx.Err()
}

// abandonLaneWaiterLocked withdraws a waiter whose caller stopped waiting.
// Before its grant it unlinks; after it, the lane it was handed (with no
// tenure begun) is handed on, exactly once. c.mu is held.
func (c *repositoryMutationCoordinator) abandonLaneWaiterLocked(waiter *repositoryLaneWaiter) {
	c.laneTelemetry.laneWaiting--
	if waiter.granted {
		c.handoffLaneLocked()
		return
	}
	c.laneQueues[waiter.priority].remove(waiter)
}

// tryTakeLaneLocked takes the lane only when it is idle. A lane being handed
// to a queued waiter is busy, so a try can never pass a queued caller.
// c.mu is held.
func (c *repositoryMutationCoordinator) tryTakeLaneLocked() bool {
	if c.laneBusy {
		return false
	}
	c.laneBusy = true
	return true
}

// releaseLane ends the current tenure and hands the lane on.
func (c *repositoryMutationCoordinator) releaseLane() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endLaneTenureLocked()
	c.handoffLaneLocked()
}

// handoffLaneLocked passes the lane to the next waiter, which then owns it
// before it wakes, or marks the lane idle. The interactive head goes first,
// except that a background head queued longer than repositoryLaneAging gets
// one grant, after which the next grant is interactive again. c.mu is held.
func (c *repositoryMutationCoordinator) handoffLaneLocked() {
	background := c.laneQueues[repositoryLaneBackground].first
	interactive := c.laneQueues[repositoryLaneInteractive].first
	if background == nil && interactive == nil {
		c.laneBusy = false
		c.laneAgedGrant = false
		return
	}
	aged := interactive != nil && background != nil && !c.laneAgedGrant &&
		time.Since(background.queued) > repositoryLaneAging
	next := background
	if interactive != nil && !aged {
		next = interactive
	}
	switch {
	case aged:
		viewmetrics.Count(viewmetrics.RepositoryLanePriorityTotal, viewmetrics.LanePriorityAged)
	case next == interactive && background != nil:
		viewmetrics.Count(viewmetrics.RepositoryLanePriorityTotal, viewmetrics.LanePriorityBypass)
	}
	c.laneAgedGrant = aged
	c.laneQueues[next.priority].remove(next)
	next.granted = true
	close(next.ready)
}

// promoteDrainLocked moves a queued reconcile drain to the interactive queue,
// for a source edit that joined its pending batch. c.mu is held.
func (c *repositoryMutationCoordinator) promoteDrainLocked() {
	waiter := c.drainLaneWaiter
	if waiter == nil || waiter.granted || waiter.priority == repositoryLaneInteractive {
		return
	}
	c.laneQueues[waiter.priority].remove(waiter)
	waiter.priority = repositoryLaneInteractive
	c.laneQueues[waiter.priority].push(waiter)
}
