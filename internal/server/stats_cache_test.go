package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// statsBlockingStore counts StatsContext calls and holds each one until the
// test releases it, so cache sequencing needs no sleeps.
type statsBlockingStore struct {
	graph.Store
	calls   atomic.Int64
	started chan struct{}
	release chan struct{}
}

func (s *statsBlockingStore) StatsContext(ctx context.Context) (graph.GraphStats, error) {
	s.calls.Add(1)
	s.started <- struct{}{}
	select {
	case <-s.release:
	case <-ctx.Done():
		return graph.GraphStats{}, ctx.Err()
	}
	return graph.GraphStats{
		TotalNodes: 7,
		ByKind:     map[string]int{"function": 7},
		ByLanguage: map[string]int{"go": 7},
	}, nil
}

func newStatsBlockingStore() *statsBlockingStore {
	return &statsBlockingStore{Store: graph.New(), started: make(chan struct{}, 16), release: make(chan struct{})}
}

func TestStatsSnapshotCacheSharesOneCollection(t *testing.T) {
	store := newStatsBlockingStore()
	var cache statsSnapshotCache
	cache.joined = make(chan struct{}, 16)

	const callers = 8
	var wg sync.WaitGroup
	results := make(chan graph.GraphStats, callers)
	for range callers {
		wg.Go(func() {
			stats, _, err := cache.get(context.Background(), store, nil)
			if err != nil {
				t.Error(err)
				return
			}
			results <- stats
		})
	}
	for range callers {
		<-cache.joined
	}
	<-store.started
	close(store.release)
	wg.Wait()
	close(results)
	for stats := range results {
		if stats.TotalNodes != 7 {
			t.Fatalf("TotalNodes=%d, want 7", stats.TotalNodes)
		}
	}
	if got := store.calls.Load(); got != 1 {
		t.Fatalf("%d concurrent callers ran %d collections, want 1", callers, got)
	}

	stats, age, err := cache.get(context.Background(), store, nil)
	if err != nil || stats.TotalNodes != 7 {
		t.Fatalf("fresh read: stats=%+v err=%v", stats, err)
	}
	// A coarse clock can report a zero age right after collection.
	if age < 0 {
		t.Fatalf("age=%v, want >= 0", age)
	}
	if got := store.calls.Load(); got != 1 {
		t.Fatalf("a read inside the TTL rescanned: calls=%d", got)
	}
}

func TestStatsSnapshotCacheSurvivesAnAbandonedWaiter(t *testing.T) {
	store := newStatsBlockingStore()
	var cache statsSnapshotCache
	cache.joined = make(chan struct{}, 2)

	survivor := make(chan graph.GraphStats, 1)
	go func() {
		stats, _, err := cache.get(context.Background(), store, nil)
		if err != nil {
			t.Error(err)
		}
		survivor <- stats
	}()
	<-cache.joined
	<-store.started

	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)
	go func() {
		_, _, err := cache.get(ctx, store, nil)
		abandoned <- err
	}()
	<-cache.joined
	cancel()
	if err := <-abandoned; err == nil {
		t.Fatal("an abandoned waiter must see its context error")
	}

	close(store.release)
	if stats := <-survivor; stats.TotalNodes != 7 {
		t.Fatalf("surviving waiter got TotalNodes=%d", stats.TotalNodes)
	}
	if got := store.calls.Load(); got != 1 {
		t.Fatalf("an abandoned waiter started another collection: calls=%d", got)
	}
}

func TestStatsSnapshotCacheCancelsWhenTheLastWaiterLeaves(t *testing.T) {
	store := newStatsBlockingStore()
	var cache statsSnapshotCache
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := cache.get(ctx, store, nil)
		done <- err
	}()
	<-store.started
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the last waiter must see its context error")
	}
	// The detached collection observes cancellation and does not cache.
	cache.mu.Lock()
	f := cache.flight
	cache.mu.Unlock()
	if f != nil {
		t.Fatal("the flight must be detached once its last waiter leaves")
	}
}
