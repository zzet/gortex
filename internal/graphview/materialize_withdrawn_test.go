package graphview

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// withdrawRouteDirty clears the working-tree slot to a pending route, the way
// a checkout mutation's Prepare does, and returns the route it left.
func withdrawRouteDirty(t *testing.T, store *store_sqlite.Store) store_sqlite.CheckoutRoute {
	t.Helper()
	ctx := context.Background()
	catalog := store.Catalog()
	route, found, err := catalog.GetCheckoutRoute(ctx, testCheckoutID)
	if err != nil || !found {
		t.Fatalf("GetCheckoutRoute: %v (found=%v)", err, found)
	}
	if err := catalog.FlipCheckoutRouteSlot(ctx, store_sqlite.FlipCheckoutRouteSlotRequest{
		CheckoutID:         testCheckoutID,
		Slot:               store_sqlite.RouteSlotDirty,
		GenerationID:       0,
		ExpectedRouteEpoch: route.RouteEpoch,
		State:              store_sqlite.RoutePending,
	}); err != nil {
		t.Fatalf("FlipCheckoutRouteSlot: %v", err)
	}
	pending, found, err := catalog.GetCheckoutRoute(ctx, testCheckoutID)
	if err != nil || !found {
		t.Fatalf("GetCheckoutRoute after the withdrawal: %v (found=%v)", err, found)
	}
	if pending.State != store_sqlite.RoutePending || pending.DirtyGenerationID != 0 || pending.CommitGenerationID != route.CommitGenerationID {
		t.Fatalf("the withdrawal left %+v", pending)
	}
	return pending
}

// The withdrawn working tree composes exactly like the route that published
// it, and is served only for the pending route the withdrawal left and only
// while the withdrawn generation still stands on that route's commit.
func TestMaterializeWithdrawnCheckoutRefusesMovedOrForeignStack(t *testing.T) {
	ctx := context.Background()

	t.Run("serves the withdrawn stack", func(t *testing.T) {
		store := openStackStore(t, "withdrawn")
		commit, dirty := seedRoutedStack(t, store)
		pending := withdrawRouteDirty(t, store)
		flat := openStackStore(t, "withdrawn-flat")
		seedStackFlatCorpus(t, flat)

		materializer := newTestMaterializer(store)
		view, err := materializer.MaterializeWithdrawnCheckout(ctx, testCheckoutID, pending, dirty)
		if err != nil {
			t.Fatalf("MaterializeWithdrawnCheckout: %v", err)
		}
		if got, want := view.Generations(), []int64{commit, dirty}; !slicesEqualInt64(got, want) {
			t.Fatalf("Generations() = %v, want %v", got, want)
		}
		for _, id := range []int64{commit, dirty} {
			if !materializer.Leases.InUse(id) {
				t.Fatalf("generation %d is not leased by the withdrawn view", id)
			}
		}
		if len(view.ID.Layers) != 1 || view.ID.Layers[0].Kind != LayerDirty || view.ID.Layers[0].Generation != dirty {
			t.Fatalf("identity layers = %+v, want the withdrawn working tree %d alone", view.ID.Layers, dirty)
		}
		if !view.ServesWithdrawnRoute() || view.ServesReadyRoute() {
			t.Fatalf("withdrawn=%v ready=%v, want a withdrawn view that is not a ready route",
				view.ServesWithdrawnRoute(), view.ServesReadyRoute())
		}
		if route, pinned := view.CheckoutMutationRoute(); !pinned || route != pending {
			t.Fatalf("pinned route = %+v (pinned=%v), want %+v", route, pinned, pending)
		}
		assertReadersAgree(t, view.Reader, flat)
		view.Close()
		assertNotLeased(t, materializer, commit, dirty)
	})

	cases := []struct {
		name string
		// arrange returns the route and working-tree generation to ask for.
		arrange func(t *testing.T, store *store_sqlite.Store, commit, dirty int64) (store_sqlite.CheckoutRoute, int64)
	}{
		{
			name: "the route moved on",
			arrange: func(t *testing.T, store *store_sqlite.Store, _, dirty int64) (store_sqlite.CheckoutRoute, int64) {
				pending := withdrawRouteDirty(t, store)
				if err := store.Catalog().FlipCheckoutRouteSlot(context.Background(), store_sqlite.FlipCheckoutRouteSlotRequest{
					CheckoutID:         testCheckoutID,
					Slot:               store_sqlite.RouteSlotDirty,
					GenerationID:       dirty,
					ExpectedRouteEpoch: pending.RouteEpoch,
					State:              store_sqlite.RouteActive,
				}); err != nil {
					t.Fatalf("FlipCheckoutRouteSlot: %v", err)
				}
				return pending, dirty
			},
		},
		{
			name: "an active route",
			arrange: func(t *testing.T, store *store_sqlite.Store, _, dirty int64) (store_sqlite.CheckoutRoute, int64) {
				route, found, err := store.Catalog().GetCheckoutRoute(context.Background(), testCheckoutID)
				if err != nil || !found {
					t.Fatalf("GetCheckoutRoute: %v (found=%v)", err, found)
				}
				return route, dirty
			},
		},
		{
			name: "a working tree rooted at another commit",
			arrange: func(t *testing.T, store *store_sqlite.Store, _, _ int64) (store_sqlite.CheckoutRoute, int64) {
				pending := withdrawRouteDirty(t, store)
				other := writeStackCommitGeneration(t, store)
				return pending, writeStackDirtyGeneration(t, store, other)
			},
		},
		{
			name: "a generation that is not a working tree",
			arrange: func(t *testing.T, store *store_sqlite.Store, commit, _ int64) (store_sqlite.CheckoutRoute, int64) {
				return withdrawRouteDirty(t, store), commit
			},
		},
		{
			name: "a retired working tree",
			arrange: func(t *testing.T, store *store_sqlite.Store, _, dirty int64) (store_sqlite.CheckoutRoute, int64) {
				pending := withdrawRouteDirty(t, store)
				setGenerationState(t, store, dirty, store_sqlite.ViewGenerationRetiring, store_sqlite.ViewGenerationReady)
				return pending, dirty
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openStackStore(t, "withdrawn-refused")
			commit, dirty := seedRoutedStack(t, store)
			route, top := tc.arrange(t, store, commit, dirty)

			materializer := newTestMaterializer(store)
			view, err := materializer.MaterializeWithdrawnCheckout(ctx, testCheckoutID, route, top)
			if err == nil {
				view.Close()
				t.Fatalf("MaterializeWithdrawnCheckout served %v, want a refusal", view.Generations())
			}
			if CodeOf(err) == "" {
				t.Fatalf("the refusal carries no view code: %v", err)
			}
			assertNotLeased(t, materializer, commit, dirty, top)
		})
	}
}
