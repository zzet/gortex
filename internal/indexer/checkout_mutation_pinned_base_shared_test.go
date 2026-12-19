package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type pinnedBaseMutationFixture struct {
	family         *committedBaseFixture
	coordinator    *CheckoutCoordinator
	lifecycle      *CheckoutLifecycle
	route          store_sqlite.CheckoutRoute
	baseGeneration int64
}

func newPinnedBaseMutationFixture(t *testing.T) pinnedBaseMutationFixture {
	t.Helper()
	family := newCommittedBaseFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	coordinator := family.coordinator(t, CheckoutCoordinatorConfig{
		Gate:     gate,
		Debounce: time.Hour,
	})
	ctx := context.Background()
	out := coordinator.reconcile(ctx)
	if out.Err != nil || out.CommitGenerationID == 0 || out.DirtyGenerationID == 0 {
		t.Fatalf("initial dependent reconcile: %+v", out)
	}
	route := family.route()
	commit, found := family.generation(route.CommitGenerationID)
	if !found || commit.BaseGenerationID <= 0 {
		t.Fatalf("routed commit does not name a committed base: %+v", commit)
	}
	baseGeneration := commit.BaseGenerationID
	advanced, _ := family.advanceCommittedBase(t, "advanced.go", "Advanced")
	current, err := coordinator.primaryBase(ctx)
	if err != nil {
		t.Fatalf("primaryBase after advance: %v", err)
	}
	if current.generationID != advanced || current.generationID == baseGeneration {
		t.Fatalf("primary base did not advance: old=%d published=%d current=%d", baseGeneration, advanced, current.generationID)
	}
	if after := family.route(); after != route {
		t.Fatalf("primary advance moved the dependent route: before=%+v after=%+v", route, after)
	}
	lifecycle := &CheckoutLifecycle{
		catalog:      family.catalog,
		store:        family.store,
		coordinators: map[string]*CheckoutCoordinator{family.checkoutID: coordinator},
	}
	return pinnedBaseMutationFixture{
		family:         family,
		coordinator:    coordinator,
		lifecycle:      lifecycle,
		route:          route,
		baseGeneration: baseGeneration,
	}
}
