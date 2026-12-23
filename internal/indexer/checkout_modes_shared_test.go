package indexer

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// familyFixture is one primary repository, one linked worktree, and whatever
// the lifecycle made of them.
type familyFixture struct {
	*lifecycleFixture
	main         string
	worktree     string
	mainPrefix   string
	primaryGraph string
	familyID     string
	automatic    store_sqlite.Checkout
}

// newFamilyFixture tracks a primary and sweeps once, which is what mints the
// worktree beside it as an automatic checkout with a coordinator.
func newFamilyFixture(t *testing.T, name string) *familyFixture {
	t.Helper()
	f := newLifecycleFixture(t)
	ctx := context.Background()

	main := f.gitRepo(name + "-main")
	worktree := f.worktreeOf(main, name+"-wt")
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: name + "-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)

	report, err := f.lc.Sweep(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, report.Coordinators, "the observed worktree is dormant until it is selected")

	out := &familyFixture{
		lifecycleFixture: f,
		main:             main,
		worktree:         worktree,
		mainPrefix:       tracked.Prefix,
		primaryGraph:     tracked.GraphID,
		familyID:         tracked.FamilyID,
	}
	out.automatic = out.otherCheckout(tracked.CheckoutID)
	// The mode-change flows this fixture serves all assume the automatic
	// checkout is being served, so wake it the way a selection would. Its
	// coordinator is then live and running exactly as a pre-dormancy sweep left
	// it, which is the state the flows below drive.
	f.activateAndWait(out.automatic.CheckoutID)
	return out
}

// otherCheckout is the family's checkout that is not the given one.
func (f *familyFixture) otherCheckout(exclude string) store_sqlite.Checkout {
	f.t.Helper()
	checkouts, err := f.catalog.ListCheckouts(context.Background(), f.familyID)
	require.NoError(f.t, err)
	for i := range checkouts {
		if checkouts[i].CheckoutID != exclude {
			return checkouts[i]
		}
	}
	f.t.Fatalf("family %s holds no checkout besides %s", f.familyID, exclude)
	return store_sqlite.Checkout{}
}

// runCoordinator drives one checkout's coordinator through a cycle, so a test
// never waits on the quiet window.
//
// The loop is stopped first, and stays stopped. Its quiet window and its poll
// are wall-clock timers, so a cycle it fires on its own lands at a moment
// nothing in the test ordered — and over a working tree the test moved in
// between, that cycle installs a route the assertions never asked for.
// Stopping it leaves the coordinator in the registry, which is what the
// lifecycle still hands out, signals and drops. The lock is still taken,
// because a cycle already in flight runs to completion under it.
func (f *lifecycleFixture) runCoordinator(checkoutID string) CheckoutCycle {
	f.t.Helper()
	coordinator := lifecycleCoordinator(f.t, f.lc, checkoutID)
	require.NoError(f.t, coordinator.Close())
	coordinator.cycleMu.Lock()
	cycle := coordinator.reconcile(context.Background())
	coordinator.cycleMu.Unlock()
	require.NoError(f.t, cycle.Err)
	return cycle
}

// routeOf reads one checkout's route.
func (f *lifecycleFixture) routeOf(checkoutID string) (store_sqlite.CheckoutRoute, bool) {
	f.t.Helper()
	route, found, err := f.catalog.GetCheckoutRoute(context.Background(), checkoutID)
	require.NoError(f.t, err)
	return route, found
}

// materialize opens the view a checkout's queries land on. The caller closes it.
func (f *lifecycleFixture) materialize(checkoutID string) *graphview.RepoView {
	f.t.Helper()
	materializer := &graphview.Materializer{
		Store: f.store, Catalog: f.catalog, Leases: f.lc.ViewLeases(),
	}
	view, err := materializer.MaterializeCheckout(context.Background(), checkoutID)
	require.NoError(f.t, err)
	return view
}

// configLists reports whether the persisted tracked set holds a path, matched
// by filesystem identity: git spells a worktree root with its symlinks
// resolved, and a temporary directory is reached through one on some
// platforms.
func (f *lifecycleFixture) configLists(path string) bool {
	f.t.Helper()
	want, err := os.Stat(path)
	for _, tracked := range f.configPaths() {
		if tracked == path {
			return true
		}
		if err != nil {
			continue
		}
		if got, statErr := os.Stat(tracked); statErr == nil && os.SameFile(got, want) {
			return true
		}
	}
	return false
}

// contentIdentities is what one repository's nodes are called in a reader,
// with the repo prefix stripped off. The prefix is part of every node id and
// it is exactly the part a mode change is allowed to have moved, so stripping
// it is what lets one working tree be compared across a move from one corpus
// to another.
func contentIdentities(r graph.Reader, prefix string) []string {
	nodes := r.GetRepoNodes(prefix)
	out := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node == nil {
			continue
		}
		out = append(out, strings.TrimPrefix(node.ID, prefix+"/"))
	}
	slices.Sort(out)
	return out
}
