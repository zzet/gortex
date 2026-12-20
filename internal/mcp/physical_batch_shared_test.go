package mcp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// A real coordinator remains available for mutations, but its next graph build
// cannot silently warm a generation-zero case between the crash and replay.
func freezePhysicalBatchRoute(t testing.TB, f *realCheckoutMutationFixture, route string) func() {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, f.srv.lifecycle.Close())
	catalog := f.store.Catalog()
	active, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Positive(t, active.DirtyGenerationID)
	switch route {
	case "cold":
		require.NoError(t, catalog.DeleteCheckoutRoute(ctx, f.checkoutID))
	case "withdrawn":
		require.NoError(t, catalog.FlipCheckoutRouteSlot(ctx, store_sqlite.FlipCheckoutRouteSlotRequest{
			CheckoutID: f.checkoutID, ExpectedRouteEpoch: active.RouteEpoch,
			Slot: store_sqlite.RouteSlotDirty, State: store_sqlite.RoutePending,
		}))
	case "active":
	default:
		t.Fatalf("unknown route fixture %q", route)
	}
	leases := graphview.NewLeaseManager()
	f.srv.materializer.Leases = leases
	fresh, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		MultiIndexer: f.srv.multiIndexer, ConfigManager: f.srv.configManager,
		Graph: f.store, Logger: f.srv.logger, ViewLeases: leases,
	})
	require.NoError(t, err)
	gate := indexer.NewViewBuildGate()
	fresh.SetBuildGate(gate)
	t.Cleanup(func() { _ = fresh.Close() })
	open := sync.OnceFunc(gate.Open)
	t.Cleanup(open)
	t.Cleanup(f.srv.DrainBackground)
	f.srv.lifecycle = fresh
	require.NoError(t, fresh.RegisterRepositoryOwner(ctx, active.GraphID))
	require.True(t, fresh.ActivateCheckout(f.checkoutID, "physical batch fixture"))
	// LiveCoordinators counts started loops before mutation admission can find them.
	require.Eventually(t, func() bool {
		_, registered := fresh.CheckoutPropagationStats(f.checkoutID)
		return registered
	}, 10*time.Second, time.Millisecond)
	current, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.Equal(t, route != "cold", found)
	require.Equal(t, route == "active", current.DirtyGenerationID > 0)
	return open
}

func physicalBatchSelection(t testing.TB, f *realCheckoutMutationFixture) (context.Context, *checkoutControlScope) {
	t.Helper()
	ctx := WithSessionCWD(WithSessionID(t.Context(), "physical-batch"), f.worktree)
	selector := graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: f.checkoutID}
	control, err := f.srv.resolveCheckoutControlScope(ctx, selector, nil)
	require.NoError(t, err)
	return withCheckoutControl(ctx, control), control
}

// Only the original execution gets an explicitly supplied physical lease. The
// continuation handler must construct its own authority from durable evidence.
func physicalBatchContext(t testing.TB, f *realCheckoutMutationFixture, ctx context.Context) (context.Context, func()) {
	t.Helper()
	control := checkoutControlFromContext(ctx)
	m, err := f.srv.lifecycle.BeginCheckoutPhysicalBatch(ctx, f.checkoutID, f.worktree, control.Checkout.Incarnation)
	require.NoError(t, err)
	view, err := openPhysicalSourceView(control.Selector, control, control.Route == nil || !graphview.RouteReady(*control.Route), false)
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	ctx = withCheckoutMutation(withRequestView(ctx, view), m, f.worktree)
	return ctx, func() {
		m.Close()
		view.close()
	}
}
