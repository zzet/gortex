package indexer

import (
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func agedRetirementFixture(t *testing.T) (*CheckoutLifecycle, *ViewBuildGate, int64) {
	t.Helper()
	store, id, started := failedRetirementFixture(t)
	l := newGenerationRetirementLifecycle(store, started)
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "refresh_ticket", time.Now() }
	l.interactiveDemand = func() bool { return true }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	return l, gate, id
}

// agedRetirementLifecycle is agedRetirementFixture's lifecycle over a failed
// generation the caller already built, so cases that leave the generation as
// they found it can share one.
func agedRetirementLifecycle(store *store_sqlite.Store, started time.Time) (*CheckoutLifecycle, *ViewBuildGate) {
	l := newGenerationRetirementLifecycle(store, started)
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "refresh_ticket", time.Now() }
	l.interactiveDemand = func() bool { return true }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	return l, gate
}
