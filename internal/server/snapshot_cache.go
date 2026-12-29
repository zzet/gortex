package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/graphview"
)

// snapshotFlight is one shared collection that every concurrent caller of a
// snapshotCache joins.
type snapshotFlight[T any] struct {
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	epoch      uint64
	superseded bool
	value      T
	err        error
	panicValue any
}

// snapshotCache serves a whole-corpus aggregate to concurrent and polled
// requests from one collection. A fresh value (younger than the cache's TTL)
// is returned without touching the store; otherwise every caller joins a
// single detached collection. A caller that gives up stops waiting, and the
// collection is cancelled only when its last waiter leaves.
type snapshotCache[T any] struct {
	mu        sync.Mutex
	value     T
	collected time.Time
	epoch     uint64
	flight    *snapshotFlight[T]
	// joined, when set, is signalled each time a caller joins a flight. Tests
	// use it to sequence callers without sleeping.
	joined chan struct{}
}

// get returns the cached value and its age, or the result of a shared
// collection by load (age zero). label names the snapshot in errors.
func (c *snapshotCache[T]) get(ctx context.Context, pin *graphview.BasePin, ttl time.Duration, epochFn func() uint64, label string, load func(context.Context) (T, error)) (T, time.Duration, error) {
	var zero T
	readEpoch := func() uint64 {
		if epochFn == nil {
			return 0
		}
		return epochFn()
	}
	for {
		if err := ctx.Err(); err != nil {
			return zero, 0, err
		}
		epoch := readEpoch()
		c.mu.Lock()
		if !c.collected.IsZero() && c.epoch == epoch && time.Since(c.collected) < ttl {
			value, age := c.value, time.Since(c.collected)
			c.mu.Unlock()
			return value, age, nil
		}
		f := c.flight
		if f != nil && f.epoch != epoch {
			// Repository withdrawal state changed while an older flight was
			// running: cancel the superseded scan and wait for it to exit
			// before launching a replacement so concurrent full scans never
			// stack up.
			f.superseded = true
			f.cancel()
			done := f.done
			c.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return zero, 0, ctx.Err()
			}
		}
		if f == nil {
			// Cancellation ends a wait, not necessarily the store read. Join the
			// request's hold before launching work that can outlive every waiter.
			hold := pin.Handoff()
			if pin != nil && hold == nil {
				c.mu.Unlock()
				return zero, 0, errors.New(label + ": base pin already released")
			}
			queryCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			f = &snapshotFlight[T]{done: make(chan struct{}), cancel: cancel, epoch: epoch}
			c.flight = f
			go func() {
				defer cancel()
				var value T
				var err error
				// Preserve request-level panic recovery and lease release even though
				// the shared query runs off the HTTP handler's goroutine.
				func() {
					defer hold.Release()
					defer func() { f.panicValue = recover() }()
					value, err = load(queryCtx)
				}()
				endEpoch := readEpoch()
				c.mu.Lock()
				f.value, f.err = value, err
				if endEpoch != f.epoch {
					f.superseded = true
				}
				if c.flight == f {
					if err == nil && f.panicValue == nil && !f.superseded && endEpoch == f.epoch {
						c.value, c.collected, c.epoch = value, time.Now(), f.epoch
					}
					c.flight = nil
				}
				close(f.done)
				c.mu.Unlock()
			}()
		}
		f.waiters++
		joined := c.joined
		c.mu.Unlock()
		if joined != nil {
			joined <- struct{}{}
		}
		select {
		case <-f.done:
			if f.panicValue != nil {
				panic(f.panicValue)
			}
			c.mu.Lock()
			superseded := f.superseded
			c.mu.Unlock()
			if superseded && ctx.Err() == nil {
				continue
			}
			return f.value, 0, f.err
		case <-ctx.Done():
			c.mu.Lock()
			f.waiters--
			if f.waiters == 0 && c.flight == f && !f.superseded {
				c.flight = nil
				f.cancel()
			}
			c.mu.Unlock()
			return zero, 0, ctx.Err()
		}
	}
}
