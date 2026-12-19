package mcp

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

type routeMoveAfterGate int

const (
	// routeKeptAfterGate leaves the route as the gate saw it.
	routeKeptAfterGate routeMoveAfterGate = iota
	// routeRepublishedAfterGate republishes the working-tree slot, so the
	// epoch moves but the route stays ready.
	routeRepublishedAfterGate
	// routeWithdrawnAfterGate writes what clearDirtySlot writes: no
	// working-tree slot, state pending.
	routeWithdrawnAfterGate
)

// moveRouteAfterGate arms the seam to move the worktree's route once, the
// first time a request passes the readiness gate. It returns how often the
// seam fired, so a test can prove the request reached the window at all.
func moveRouteAfterGate(t *testing.T, stack *viewStack, move routeMoveAfterGate) *atomic.Int32 {
	t.Helper()
	fired := new(atomic.Int32)
	catalog := stack.store.Catalog()
	stack.srv.viewRouteGatePassed = func(ctx context.Context, checkoutID string) {
		if checkoutID != viewTestWorktree || fired.Add(1) != 1 || move == routeKeptAfterGate {
			return
		}
		route, found, err := catalog.GetCheckoutRoute(ctx, checkoutID)
		if err != nil || !found || !graphview.RouteReady(route) {
			t.Errorf("the gate passed a route that is not ready: %+v (found=%v, err=%v)", route, found, err)
			return
		}
		flip := store_sqlite.FlipCheckoutRouteSlotRequest{
			CheckoutID:         checkoutID,
			Slot:               store_sqlite.RouteSlotDirty,
			GenerationID:       stack.dirty,
			State:              store_sqlite.RouteActive,
			ExpectedRouteEpoch: route.RouteEpoch,
		}
		if move == routeWithdrawnAfterGate {
			flip.GenerationID, flip.State = 0, store_sqlite.RoutePending
		}
		if err := catalog.FlipCheckoutRouteSlot(ctx, flip); err != nil {
			t.Errorf("move the route after the gate: %v", err)
		}
	}
	return fired
}
