package indexer

import (
	"testing"
	"time"
)

// idleLifecycle is a lifecycle over f whose clock stands `ahead` in the
// future, with c as the checkout's live coordinator.
func idleLifecycle(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, ahead time.Duration) *CheckoutLifecycle {
	t.Helper()
	l := newGenerationRetirementLifecycle(f.store, time.Now())
	l.leases = f.leases
	future := time.Now().Add(ahead)
	l.now = func() time.Time { return future }
	l.coordinators = map[string]*CheckoutCoordinator{f.checkoutID: c}
	return l
}

// owedGenerations lists what the lifecycle owes the sweep.
func (l *CheckoutLifecycle) owedGenerations() []int64 {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	out := make([]int64, 0, len(l.owed))
	for id := range l.owed {
		out = append(out, id)
	}
	return out
}
