package store_sqlite

import (
	"context"
	"log"
	"sync"
	"time"
)

const (
	// contractCohortWriteTimeout bounds one queued write or prune: the write
	// gate can be held by a long writer, and the queue must keep moving.
	contractCohortWriteTimeout = 15 * time.Second
	// contractCohortCloseFlush bounds how long Close waits for queued rows, so
	// a cohort published just before shutdown is still there after a restart.
	contractCohortCloseFlush = 5 * time.Second
	// contractPublishedCohortCap bounds the table. There is one row per actor
	// (checkout plus repository set); rows for removed checkouts or repository
	// sets nobody asks for again are dropped oldest first past the cap.
	contractPublishedCohortCap = 1024
)

// cohortOp is the pending operation for one cohort key: the latest publication
// to save, or a compare-and-delete of a row a reader found unusable.
type cohortOp struct {
	save  *StoredContractCohort
	prune *StoredContractCohort
}

// contractCohortQueue applies cohort rows off the callers' paths. A publishing
// job and a consumer read only record what they want; one background worker
// takes the write gate. The latest operation per key wins.
type contractCohortQueue struct {
	mu      sync.Mutex
	pending map[string]cohortOp
	// busy counts operations taken but not yet applied, so a flush also waits
	// for the batch in hand.
	busy    int
	wake    chan struct{}
	idle    *sync.Cond
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	running bool
	closed  bool
}

// QueueContractPublishedCohort records an actor's latest published cohort for
// the background writer. It never blocks on the store: the row is discovery
// metadata (serving re-validates everything), so the publish path does not
// wait for it. A later publication for the same key replaces a pending one.
func (s *Store) QueueContractPublishedCohort(cohort StoredContractCohort) {
	s.cohortQueue.enqueue(s, cohort.CohortKey, cohortOp{save: &cohort})
}

// QueueContractPublishedCohortPrune asks the background writer to delete the
// row the caller loaded and found terminally unusable. It is a
// compare-and-delete on the loaded content, and a publication pending for the
// same key cancels it, so a newer row is never removed.
func (s *Store) QueueContractPublishedCohortPrune(cohort *StoredContractCohort) {
	if cohort == nil || cohort.CohortKey == "" {
		return
	}
	s.cohortQueue.enqueue(s, cohort.CohortKey, cohortOp{prune: cohort})
}

// FlushContractPublishedCohorts waits until every operation queued before the
// call has been applied (or dropped), or ctx ends.
func (s *Store) FlushContractPublishedCohorts(ctx context.Context) error {
	q := &s.cohortQueue
	q.mu.Lock()
	q.initLocked()
	q.mu.Unlock()
	done := make(chan struct{})
	go func() {
		q.mu.Lock()
		for q.running && (len(q.pending) > 0 || q.busy > 0) && ctx.Err() == nil {
			q.idle.Wait()
		}
		q.mu.Unlock()
		close(done)
	}()
	select {
	case <-done:
		return ctx.Err()
	case <-ctx.Done():
		q.mu.Lock()
		q.idle.Broadcast()
		q.mu.Unlock()
		return ctx.Err()
	}
}

func (q *contractCohortQueue) enqueue(s *Store, key string, op cohortOp) {
	if key == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.initLocked()
	if op.prune != nil {
		if prior, ok := q.pending[key]; ok && prior.save != nil {
			// A newer publication is already on its way; the prune would only
			// race it.
			return
		}
	}
	q.pending[key] = op
	if !q.running {
		q.running = true
		q.done = make(chan struct{})
		go q.run(s)
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *contractCohortQueue) initLocked() {
	if q.pending == nil {
		q.pending = make(map[string]cohortOp)
		q.wake = make(chan struct{}, 1)
		q.idle = sync.NewCond(&q.mu)
		q.ctx, q.cancel = context.WithCancel(context.Background())
	}
}

func (q *contractCohortQueue) run(s *Store) {
	defer close(q.done)
	for {
		q.mu.Lock()
		for len(q.pending) == 0 && !q.closed {
			q.mu.Unlock()
			<-q.wake
			q.mu.Lock()
		}
		if len(q.pending) == 0 {
			q.running = false
			q.idle.Broadcast()
			q.mu.Unlock()
			return
		}
		batch := q.pending
		q.pending = make(map[string]cohortOp)
		q.busy = len(batch)
		q.mu.Unlock()

		saved := false
		for _, op := range batch {
			if q.ctx.Err() != nil {
				break
			}
			ctx, cancel := context.WithTimeout(q.ctx, contractCohortWriteTimeout)
			var err error
			switch {
			case op.save != nil:
				err = s.SaveContractPublishedCohortContext(ctx, *op.save)
				saved = saved || err == nil
			case op.prune != nil:
				err = s.DeleteContractPublishedCohortIfUnchangedContext(ctx, op.prune)
			}
			cancel()
			if err != nil {
				log.Printf("store_sqlite: contract cohort write failed: %v", err)
			}
		}
		if saved && q.ctx.Err() == nil {
			ctx, cancel := context.WithTimeout(q.ctx, contractCohortWriteTimeout)
			if err := s.trimContractPublishedCohorts(ctx, contractPublishedCohortCap); err != nil {
				log.Printf("store_sqlite: contract cohort trim failed: %v", err)
			}
			cancel()
		}

		q.mu.Lock()
		q.busy = 0
		q.idle.Broadcast()
		q.mu.Unlock()
	}
}

// close flushes what is queued (bounded) and stops the worker. Operations
// queued afterwards are dropped.
func (q *contractCohortQueue) close(s *Store) {
	ctx, cancel := context.WithTimeout(context.Background(), contractCohortCloseFlush)
	defer cancel()
	q.closeWithFlush(ctx, s)
}

func (q *contractCohortQueue) closeWithFlush(ctx context.Context, s *Store) {
	q.mu.Lock()
	q.closed = true
	done := q.done
	if q.wake != nil {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
	q.mu.Unlock()
	if done == nil {
		return
	}
	if err := s.FlushContractPublishedCohorts(ctx); err != nil {
		log.Printf("store_sqlite: contract cohort flush at close: %v", err)
	}
	// Cancel an in-flight write before closing the pools. Joining the worker
	// also covers a trim that had already started before cancellation.
	q.cancel()
	q.mu.Lock()
	clear(q.pending)
	q.mu.Unlock()
	<-done
}
