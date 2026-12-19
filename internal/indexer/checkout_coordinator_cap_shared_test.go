package indexer

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// capTestLifecycle is a bare lifecycle with parking on at a configured cap
// and a fixed clock. Its park records the choice and removes the coordinator
// from the registry; the real park primitive needs a catalog and is covered
// by the fixture tests below.
type capTestLifecycle struct {
	*CheckoutLifecycle
	recMu    sync.Mutex
	parked   []string
	clockNow time.Time
}

func newCapTestLifecycle(t *testing.T, maxLive int) *capTestLifecycle {
	t.Helper()
	tl := &capTestLifecycle{clockNow: time.Unix(2_000_000, 0)}
	l := &CheckoutLifecycle{
		logger:                zap.NewNop(),
		now:                   func() time.Time { return tl.clockNow },
		coordinators:          map[string]*CheckoutCoordinator{},
		coordinatorActivating: map[string]struct{}{},
		started:               map[string][]*CheckoutCoordinator{},
	}
	l.capState.limits = CoordinatorLimits{Parking: true, MaxLive: maxLive}
	l.capState.routeReady = func(context.Context, string) bool { return true }
	tl.CheckoutLifecycle = l
	return tl
}

// park stands in for parkCoordinator on a lifecycle with no catalog.
func (tl *capTestLifecycle) park(_ context.Context, id string, expected *CheckoutCoordinator, reason string) bool {
	tl.coordMu.Lock()
	if tl.coordinators[id] != expected || tl.parkBusyLocked(id, expected) {
		tl.coordMu.Unlock()
		return false
	}
	delete(tl.coordinators, id)
	tl.coordMu.Unlock()
	tl.recMu.Lock()
	tl.parked = append(tl.parked, id+":"+reason)
	tl.recMu.Unlock()
	return true
}

func (tl *capTestLifecycle) parkOverCap() []string {
	return tl.parkOverCapWith(context.Background(), tl.park)
}

// add registers a bare coordinator last used `ago` before the clock.
func (tl *capTestLifecycle) add(id string, ago time.Duration) *CheckoutCoordinator {
	c := &CheckoutCoordinator{checkoutID: id}
	tl.coordMu.Lock()
	tl.coordinators[id] = c
	tl.coordMu.Unlock()
	tl.idle.noteUse(id, tl.clockNow.Add(-ago))
	return c
}

func (tl *capTestLifecycle) parkedIDs() []string {
	tl.recMu.Lock()
	defer tl.recMu.Unlock()
	return slices.Clone(tl.parked)
}
