package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/platform"
)

// Activation can start a loop before mutation admission can find it. Wait
// for this checkout, not a coordinator count shared by its whole family.
func awaitPhysicalBatchCoordinator(t testing.TB, f *realCheckoutMutationFixture) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, registered := f.srv.lifecycle.CheckoutPropagationStats(f.checkoutID)
		return registered
	}, 20*time.Second, time.Millisecond, "checkout %s did not register", f.checkoutID)
}

// Read the outer version, not readBatchManifest's public v1 receipt: that
// receipt is the same version even for a v2 physical transaction.
func requireRoutedBatchJournal(t testing.TB, id string) batchTransactionReceipt {
	t.Helper()
	data, err := platform.ReadFile(batchManifestPath(id))
	require.NoError(t, err)
	var receipt batchTransactionReceipt
	require.NoError(t, json.Unmarshal(data, &receipt))
	require.Equal(t, 1, receipt.Version)
	require.Equal(t, id, receipt.TransactionID)
	return receipt
}

// A real coordinator remains available for mutations, but its next graph build
// cannot silently warm a generation-zero case before admission or replay.
func freezePhysicalBatchRoute(t testing.TB, f *realCheckoutMutationFixture, route string) func() {
	t.Helper()
	require.NoError(t, f.srv.lifecycle.Close())
	return startGatedPhysicalBatchRoute(t, f, route)
}

// Start from the catalog left by the stopped coordinator, without allowing
// the replacement coordinator to publish before the test releases its gate.
func startGatedPhysicalBatchRoute(t testing.TB, f *realCheckoutMutationFixture, route string) func() {
	t.Helper()
	open := startDormantPhysicalBatchRoute(t, f, route)
	require.True(t, f.srv.lifecycle.ActivateCheckout(f.checkoutID, "physical batch fixture"))
	awaitPhysicalBatchCoordinator(t, f)
	return open
}

// A restarted daemon knows the checkout but has no coordinator for it: the
// first request that uses the worktree has to bring one up.
func startDormantPhysicalBatchRoute(t testing.TB, f *realCheckoutMutationFixture, route string) func() {
	t.Helper()
	ctx := t.Context()
	catalog := f.store.Catalog()
	active, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Positive(t, active.DirtyGenerationID)
	switch route {
	case "cold":
		require.NoError(t, catalog.DeleteCheckoutRoute(ctx, f.checkoutID))
	case "pending":
		// Rebuilding both layers, unlike withdrawal of just the dirty slot.
		require.NoError(t, catalog.UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
			CheckoutID: f.checkoutID, GraphID: active.GraphID,
			RouteEpoch: active.RouteEpoch + 1, State: store_sqlite.RoutePending,
		}))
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
	_, registered := fresh.CheckoutPropagationStats(f.checkoutID)
	require.False(t, registered, "the restarted checkout is not dormant")
	current, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.Equal(t, route != "cold", found)
	require.Equal(t, route == "active", current.DirtyGenerationID > 0)
	switch route {
	case "active":
		require.True(t, graphview.RouteReady(current))
	case "pending", "withdrawn":
		require.Equal(t, store_sqlite.RoutePending, current.State)
		require.Equal(t, route == "withdrawn", current.CommitGenerationID > 0)
	}
	return open
}

func requireNoBatchTickets(t testing.TB, f *realCheckoutMutationFixture) {
	t.Helper()
	f.srv.mutationReceipts.Range(func(key, _ any) bool {
		t.Errorf("unexpected publication ticket %v", key)
		return false
	})
}

func requireWorktreeBatchOriginals(t testing.TB, f *realCheckoutMutationFixture) {
	t.Helper()
	for root, name := range map[string]string{f.primary: "Old", f.worktree: "New"} {
		requireWorktreeBatchFile(t, root, "edit.go", "package repo\n\nfunc "+name+"() {}\n", 0o600)
		requireWorktreeBatchFile(t, root, "caller.go", "package repo\n\nfunc Caller"+name+"() { "+name+"() }\n", 0o640)
	}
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
