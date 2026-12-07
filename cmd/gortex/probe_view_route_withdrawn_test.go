package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A probe checks the route ready through the binding (ExplainView) and then
// materializes from a second route read. A writer that withdraws the
// working-tree slot between the two left the commit generation alone, and the
// probe answered it as the worktree's own exact view. The probe must answer
// that window as unrouted, and a route that stayed ready must still be exact.
func TestProbeViewRouteWithdrawnAfterTheBindingIsNotExact(t *testing.T) {
	f := newParityFixture(t)
	f.route(t)
	ctx := t.Context()
	initialRoute, found, err := f.catalog.GetCheckoutRoute(ctx, parityWorktreeID)
	require.NoError(t, err)
	require.True(t, found && graphview.RouteReady(initialRoute))
	commit := initialRoute.CommitGenerationID
	leases := f.controller.viewMaterializer.Leases
	require.False(t, leases.InUse(commit), "fixture must start with an unleased commit generation")

	withdraw := false
	fired := 0
	f.controller.probeViewBindingRead = func(ctx context.Context, checkoutID string) {
		fired++
		if !withdraw || checkoutID != parityWorktreeID {
			return
		}
		route, found, err := f.catalog.GetCheckoutRoute(ctx, checkoutID)
		require.NoError(t, err)
		require.True(t, found && graphview.RouteReady(route), "the binding passed a route that is not ready: %+v", route)
		// What clearDirtySlot writes.
		require.NoError(t, f.catalog.FlipCheckoutRouteSlot(ctx, store_sqlite.FlipCheckoutRouteSlotRequest{
			CheckoutID:         checkoutID,
			Slot:               store_sqlite.RouteSlotDirty,
			GenerationID:       0,
			State:              store_sqlite.RoutePending,
			ExpectedRouteEpoch: route.RouteEpoch,
		}))
	}

	ready := f.cliView(t, f.worktreeRoot)
	require.Equal(t, 1, fired, "the probe never reached the window between the binding and materialization")
	require.NotNil(t, ready)
	assert.True(t, ready.Exact, "a route that stayed ready was not answered exact: %+v", ready)
	assert.Equal(t, daemon.ProbeViewWorktree, ready.Kind)
	require.False(t, leases.InUse(commit), "the ready probe left a commit generation lease")

	withdraw = true
	probe := f.cliView(t, f.worktreeRoot)
	require.Equal(t, 2, fired, "the second probe never reached the window")
	require.NotNil(t, probe)
	assert.False(t, probe.Exact, "the commit generation alone was answered as the worktree's exact view: %+v", probe)
	assert.Equal(t, daemon.ProbeViewUnrouted, probe.Kind)
	assert.Equal(t, daemon.FallbackViewBuilding, probe.FallbackReason)
	assert.False(t, leases.InUse(commit), "the withdrawn probe left a commit generation lease")

	// The pending route still materializes and leases its commit generation.
	view, err := f.controller.viewMaterializer.MaterializeCheckout(ctx, parityWorktreeID)
	require.NoError(t, err)
	assert.False(t, view.ServesReadyRoute())
	assert.True(t, leases.InUse(commit), "a materialized pending route must lease its commit generation")
	view.Close()
	assert.False(t, leases.InUse(commit))
}
