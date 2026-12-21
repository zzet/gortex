package indexer

import (
	"context"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
)

// cohortSibling registers a second repository: a roster owner, a checkout row
// naming a committed tree, and the dedicated graph that binds them. It is what
// the reconciler records for a tracked repository that has no published
// generation yet, which is the cheapest real roster member a test can make.
type cohortSibling struct {
	prefix     string
	graphID    string
	checkoutID string
}

func registerCohortSibling(t *testing.T, f *coordinatorFixture, prefix, headTree string) cohortSibling {
	t.Helper()
	sibling := cohortSibling{
		prefix:     prefix,
		graphID:    GraphIDFor(prefix),
		checkoutID: "checkout-" + prefix,
	}
	err := f.leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID:     sibling.graphID,
		CheckoutID:  sibling.checkoutID,
		Incarnation: "incarnation-" + prefix,
		RepoPrefix:  prefix,
	})
	if err != nil {
		t.Fatalf("register the %s repository owner: %v", prefix, err)
	}
	if headTree != "" {
		bindCohortSiblingCorpus(t, f, sibling, headTree)
	}
	return sibling
}

// bindCohortSiblingCorpus gives a registered sibling the catalog rows that name
// its committed corpus. Until they exist the repository is tracked but not
// indexed, which is one of the transients the refusal path has to survive.
func bindCohortSiblingCorpus(t *testing.T, f *coordinatorFixture, sibling cohortSibling, headTree string) {
	t.Helper()
	ctx := context.Background()
	err := f.catalog.AllocateCheckout(ctx, store_sqlite.Checkout{
		CheckoutID:    sibling.checkoutID,
		Incarnation:   "incarnation-" + sibling.prefix,
		FamilyID:      f.familyID,
		RootPath:      f.primary + "-" + sibling.prefix,
		GitDir:        f.primary + "-" + sibling.prefix + "/.git",
		AdminName:     "@" + sibling.prefix,
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeDedicated,
		EffectiveMode: store_sqlite.CheckoutModeDedicated,
		HeadRef:       "refs/heads/main",
		HeadTree:      headTree,
	})
	if err != nil {
		t.Fatalf("allocate the %s checkout: %v", sibling.prefix, err)
	}
	err = f.catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID:         sibling.graphID,
		OwnerCheckoutID: sibling.checkoutID,
		RepoPrefix:      sibling.prefix,
		FamilyID:        f.familyID,
		State:           reconcile.GraphStateReady,
	})
	if err != nil {
		t.Fatalf("bind the %s dedicated graph: %v", sibling.prefix, err)
	}
}

// workspaceOf is the WorkspaceMembers seam in its production shape: a set of
// repo prefixes, answered fresh on every call.
func workspaceOf(prefixes ...string) func() map[string]bool {
	return func() map[string]bool {
		out := make(map[string]bool, len(prefixes))
		for _, prefix := range prefixes {
			out[prefix] = true
		}
		return out
	}
}

// mutableWorkspace is the WorkspaceMembers seam with a set the test can move.
//
// It is the shape production has: MultiIndexer.ReposInWorkspace answers from
// the live repository topology, so tracking a repository into this workspace —
// or untracking one out of it — changes what the coordinator's next call sees,
// with nothing having to tell the coordinator about it.
type mutableWorkspace struct {
	mu      sync.Mutex
	members map[string]bool
}

func newMutableWorkspace(prefixes ...string) *mutableWorkspace {
	w := &mutableWorkspace{members: map[string]bool{}}
	for _, prefix := range prefixes {
		w.members[prefix] = true
	}
	return w
}

func (w *mutableWorkspace) add(prefix string) {
	w.mu.Lock()
	w.members[prefix] = true
	w.mu.Unlock()
}

// seam renders it the way ReposInWorkspace does: a fresh map per call.
func (w *mutableWorkspace) seam() func() map[string]bool {
	return func() map[string]bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		out := make(map[string]bool, len(w.members))
		for prefix, in := range w.members {
			out[prefix] = in
		}
		return out
	}
}
