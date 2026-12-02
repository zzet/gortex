package gitcmd

import (
	"container/list"
	"context"
	"sync"
	"time"
)

const backgroundAging = 2 * time.Second

type gitLimiter struct {
	mu     sync.Mutex
	limit  int
	active int

	interactive list.List
	rotation    list.List // active background checkout queues
	checkouts   map[string]*backgroundQueue
	arrival     list.List // background waiters in time order for the aging check

	// When both classes are saturated, an overdue background grant
	// must be followed by an interactive grant.
	agedGrant bool
}

type backgroundQueue struct {
	key     string
	waiters list.List
	element *list.Element
}

type gitWaiter struct {
	ready    chan struct{}
	queuedAt time.Time
	element  *list.Element
	checkout *backgroundQueue
	arrival  *list.Element
}

func (l *gitLimiter) acquire(ctx context.Context, dir string) error {
	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return err
	}
	if l.active < l.limit {
		// Slots are handed to queued waiters before releasing the mutex,
		// so an available slot here means neither queue has waiters.
		l.active++
		l.mu.Unlock()
		return nil
	}
	waiter := &gitWaiter{ready: make(chan struct{})}
	if ClassFromContext(ctx) == Interactive {
		waiter.element = l.interactive.PushBack(waiter)
	} else {
		l.enqueueBackground(waiter, checkoutFromContext(ctx, dir))
	}
	l.mu.Unlock()

	select {
	case <-waiter.ready:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		l.mu.Lock()
		if waiter.element == nil {
			// A grant racing cancellation reserved a slot for us.
			l.active--
		} else {
			l.remove(waiter)
		}
		l.grant()
		l.mu.Unlock()
		return err
	}
	return nil
}

func (l *gitLimiter) release() {
	l.mu.Lock()
	l.active--
	l.grant()
	l.mu.Unlock()
}

func (l *gitLimiter) resize(limit int) {
	l.mu.Lock()
	l.limit = limit
	l.grant()
	l.mu.Unlock()
}

// enqueueBackground, remove and grant run under the limiter mutex.
func (l *gitLimiter) enqueueBackground(waiter *gitWaiter, key string) {
	checkout := l.checkouts[key]
	if checkout == nil {
		if l.checkouts == nil {
			l.checkouts = make(map[string]*backgroundQueue)
		}
		checkout = &backgroundQueue{key: key}
		checkout.element = l.rotation.PushBack(checkout)
		l.checkouts[key] = checkout
	}
	waiter.queuedAt = time.Now()
	waiter.checkout = checkout
	waiter.element = checkout.waiters.PushBack(waiter)
	waiter.arrival = l.arrival.PushBack(waiter)
}

func (l *gitLimiter) remove(waiter *gitWaiter) {
	checkout := waiter.checkout
	if checkout == nil {
		l.interactive.Remove(waiter.element)
	} else {
		checkout.waiters.Remove(waiter.element)
		l.arrival.Remove(waiter.arrival)
		if checkout.waiters.Len() == 0 {
			l.rotation.Remove(checkout.element)
			delete(l.checkouts, checkout.key)
		}
	}
	waiter.element = nil
}

func (l *gitLimiter) grant() {
	for l.active < l.limit {
		interactive := l.interactive.Front()
		background := l.rotation.Front()
		if interactive == nil && background == nil {
			l.agedGrant = false
			return
		}
		var waiter *gitWaiter
		if background != nil && (interactive == nil ||
			!l.agedGrant && time.Since(l.arrival.Front().Value.(*gitWaiter).queuedAt) >= backgroundAging) {
			checkout := background.Value.(*backgroundQueue)
			waiter = checkout.waiters.Front().Value.(*gitWaiter)
			l.rotation.MoveToBack(background)
			l.agedGrant = interactive != nil
		} else {
			waiter = interactive.Value.(*gitWaiter)
			l.agedGrant = false
		}
		l.remove(waiter)
		l.active++
		close(waiter.ready)
	}
}
