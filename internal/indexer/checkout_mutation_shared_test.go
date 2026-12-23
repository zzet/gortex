package indexer

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

func newCheckoutMutationFixture(t testing.TB) (*coordinatorFixture, *CheckoutCoordinator, *CheckoutLifecycle) {
	t.Helper()
	return newCheckoutMutationFixtureWith(t, nil)
}

// newCheckoutMutationFixtureWith is newCheckoutMutationFixture over a builder
// configure adjusts before the coordinator starts (nil: the default builder).
func newCheckoutMutationFixtureWith(t testing.TB, configure func(*SparseGenerationBuilder)) (*coordinatorFixture, *CheckoutCoordinator, *CheckoutLifecycle) {
	t.Helper()
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	// The hour-long window parks the loop so every cycle is driven by hand;
	// refresh tickets' demand wakes take the same window here.
	cfg := CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, debounceDemand: true}
	if configure != nil {
		cfg.Builder = builderNewBuilder(f.store)
		configure(cfg.Builder)
	}
	c := f.coordinator(t, cfg)
	if out := c.reconcile(context.Background()); out.Err != nil || out.DirtyGenerationID == 0 {
		t.Fatalf("initial reconcile: %+v", out)
	}
	l := &CheckoutLifecycle{
		catalog:      f.catalog,
		store:        f.store,
		coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c},
	}
	return f, c, l
}

// newCheckoutMutationAuthorityFixture is the mutation fixture with a real
// output-generation authority installed the way NewSharedServer installs it:
// on the MultiIndexer the lifecycle resolves through.
func newCheckoutMutationAuthorityFixture(t *testing.T) (*coordinatorFixture, *CheckoutLifecycle, *OutputGenerationAuthority) {
	t.Helper()
	f, _, l := newCheckoutMutationFixture(t)
	authority := NewOutputGenerationAuthority(f.leases)
	mi := NewMultiIndexer(graph.New(), newTestRegistry(), nil, newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	mi.SetOutputGenerationAuthority(authority)
	l.mi = mi
	return f, l, authority
}
