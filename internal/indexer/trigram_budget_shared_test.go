package indexer

import "time"

func newTestTrigramBudget(ttl time.Duration, maxLive int, clock *time.Time) *trigramBudget {
	b := newTrigramBudget(ttl, maxLive, -1)
	b.now = func() time.Time { return *clock }
	// These tests exercise eviction, not promotion: build on first demand
	// so a searcher exists to evict. Promotion has its own test.
	b.promoteAfter = 1
	// Fake-clock tests drive expiry by touch; do not arm a real timer against
	// an artificial wall clock.
	b.afterFunc = nil
	return b
}
