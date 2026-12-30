package indexer

import (
	"context"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/graphview"
)

// A waiter arriving after a marker was issued cannot use it to order its
// own earlier saves. Queue it in the next cohort, never the active one.
type relationBarriers struct {
	mu      sync.Mutex
	running bool
	next    *relationBarrierBatch
}

type relationBarrierBatch struct {
	done chan struct{}
	ok   bool
}

func (w *Watcher) relationBarrier(ctx context.Context) bool {
	return w.waitRelationBarrier(ctx, w.issueRelationMarker, 50*time.Millisecond)
}

func (w *Watcher) waitRelationBarrier(ctx context.Context, issue func() bool, budget time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	q := &w.relations.barriers
	q.mu.Lock()
	batch := q.next
	if batch == nil {
		batch = &relationBarrierBatch{done: make(chan struct{})}
		q.next = batch
	}
	if !q.running {
		q.running = true
		if !w.startRelationWork(func() { w.runRelationBarriers(issue) }) {
			q.running, q.next = false, nil
			close(batch.done)
		}
	}
	q.mu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/4)
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-batch.done:
		return batch.ok
	case <-ctx.Done():
	case <-w.done:
	case <-timer.C:
	}
	return false
}

func (w *Watcher) runRelationBarriers(issue func() bool) {
	q := &w.relations.barriers
	for {
		q.mu.Lock()
		batch := q.next
		if batch == nil {
			q.running = false
			q.mu.Unlock()
			return
		}
		q.next = nil
		q.mu.Unlock()
		batch.ok = issue()
		close(batch.done)
	}
}

func (w *Watcher) startRelationWork(work func()) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return false
	}
	w.asyncWork.Go(work)
	return true
}

// Refreshes and validation scans are shared only within the same owner and
// generation. A caller never inherits another caller's cancellation or timer.
type relationFlightKey struct {
	index  *Indexer
	watch  relationWatchStamp
	source graphview.BaseSourceStamp
	verify bool
}

type relationFlights struct {
	mu     sync.Mutex
	active map[relationFlightKey]*relationFlight
}

type relationFlight struct {
	done      chan struct{}
	users     int
	started   bool
	cancel    context.CancelFunc
	inventory *relationInventory
	err       error
	panic     any
}

type relationWork func(context.Context) (*relationInventory, error)

func (w *Watcher) shareRelationWork(ctx context.Context, key relationFlightKey, work relationWork) (*relationInventory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := &w.relations.work
	g.mu.Lock()
	f := g.active[key]
	// Without an ordered event stream, a source stamp identifies the graph,
	// not the bytes on disk. A reader arriving after a scan started must join
	// the next scan. Queue one such cohort behind the current scan.
	if f == nil || key.watch.status == nil && f.started {
		var previous <-chan struct{}
		if f != nil {
			previous = f.done
		}
		workCtx, cancel := context.WithCancel(w.stopCtx)
		f = &relationFlight{done: make(chan struct{}), cancel: cancel}
		if g.active == nil {
			g.active = make(map[relationFlightKey]*relationFlight)
		}
		g.active[key] = f
		if !w.startRelationWork(func() {
			defer func() {
				f.panic = recover()
				cancel()
				g.mu.Lock()
				if g.active[key] == f {
					delete(g.active, key)
				}
				close(f.done)
				g.mu.Unlock()
			}()
			if previous != nil {
				select {
				case <-previous:
				case <-workCtx.Done():
					f.err = workCtx.Err()
					return
				}
			}
			if key.watch.status == nil {
				g.mu.Lock()
				f.started = true
				g.mu.Unlock()
			}
			f.inventory, f.err = work(workCtx)
		}) {
			delete(g.active, key)
			cancel()
			g.mu.Unlock()
			return nil, errWatcherStopped
		}
	}
	f.users++
	g.mu.Unlock()
	select {
	case <-f.done:
		if f.panic != nil {
			panic(f.panic)
		}
		return f.inventory, f.err
	case <-ctx.Done():
		g.mu.Lock()
		f.users--
		if f.users == 0 && g.active[key] == f {
			delete(g.active, key)
			f.cancel()
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}
