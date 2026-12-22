package indexer

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graphview"
)

const chainIslandTwo = "package fixture\n\nfunc Island() {\n}\n\nfunc IslandTwo() {\n}\n"

func chainCoordinator(t *testing.T, cfg CheckoutCoordinatorConfig) (*coordinatorFixture, *CheckoutCoordinator) {
	t.Helper()
	f := newCoordinatorFixture(t)
	return f, f.inertCoordinator(t, cfg)
}

func chainMaterialize(t *testing.T, f *coordinatorFixture) *graphview.RepoView {
	t.Helper()
	materializer := &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases}
	view, err := materializer.MaterializeCheckout(context.Background(), f.checkoutID)
	if err != nil {
		t.Fatalf("MaterializeCheckout: %v", err)
	}
	return view
}

// chainAssertFlat requires the served checkout view to equal a clean whole
// index of the worktree as it is now.
func chainAssertFlat(t *testing.T, f *coordinatorFixture, label string) {
	t.Helper()
	view := chainMaterialize(t, f)
	defer view.Close()
	flat := builderOpenStore(t, "flat-"+label)
	builderIndex(t, flat, f.worktree)
	builderAssertReadersAgree(t, view.Reader, flat)
}
