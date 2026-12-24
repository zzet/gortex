package indexer

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graphview"
)

// A routed checkout with no live coordinator is the state a daemon restart
// leaves every routed worktree in (TestRestartLeavesRoutedWorktreesDormantAndRebuildsNothing):
// its route is durable, so graph reads are served off it at once, and nothing
// starts a coordinator until something selects the checkout. A text search is
// the one read that needs a live coordinator, so the search starts it and
// waits for it, bounded, instead of answering that nothing indexes the
// working copy.

// dormantRoutedFamily tracks a primary, adds linked worktrees after the
// family's startup inventory so each gets a coordinator, routes each over an
// uncommitted file holding a marker, and restarts the daemon with limits as
// its coordinator limits. It returns the checkout ids in the order of names;
// every one is routed and none is live.
func dormantRoutedFamily(t *testing.T, f *lifecycleFixture, limits CoordinatorLimits, names ...string) []string {
	t.Helper()
	ctx := context.Background()
	main := f.gitRepo("dormant-main")
	entry := config.RepoEntry{Path: main, Name: "dormant-main"}
	tracked, err := f.lc.Register(ctx, entry, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	_, err = f.lc.Sweep(ctx)
	require.NoError(t, err)

	roots := make([]string, len(names))
	for i, name := range names {
		roots[i] = f.worktreeOf(main, name)
	}
	report, err := f.lc.Sweep(ctx)
	require.NoError(t, err)
	require.Equal(t, len(names), report.Coordinators, "each runtime worktree gets its coordinator")

	ids := make([]string, len(names))
	for i, name := range names {
		ids[i] = f.automaticCheckoutID(tracked.FamilyID, name)
		writeFile(t, filepath.Join(roots[i], "marker.go"), "package a\n\n// "+dormantMarker(name)+"\nfunc Marker() {}\n")
		out := f.runCoordinator(ids[i])
		require.NotZero(t, out.DirtyGenerationID, "worktree %s routed no working-tree layer", name)
	}

	f.restart()
	// Set before the restarted lifecycle seeds or activates anything, and with
	// no park loop running (the fixture starts none), so nothing reads the
	// limits concurrently; a test runs the cap rule by hand.
	f.lc.capState.limits = limits
	_, err = f.mi.TrackRepoCtx(ctx, entry)
	require.NoError(t, err)
	require.NoError(t, f.lc.Seed(ctx))
	require.Zero(t, f.lc.LiveCoordinators(""), "fixture: the restart must leave the routed worktrees dormant")
	for i, id := range ids {
		route, found := f.routeOf(id)
		require.True(t, found, "worktree %s lost its route across the restart", names[i])
		require.True(t, graphview.RouteReady(route), "worktree %s: route not ready after the restart: %+v", names[i], route)
	}
	return ids
}

func dormantMarker(name string) string { return "dormant-routed-marker-" + name }

func TestDormantRoutedCheckoutSearchStartsItsCoordinator(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ids := dormantRoutedFamily(t, f, CoordinatorLimits{}, "dormant-wt")
	id := ids[0]

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	matches, served, err := f.lc.GrepCheckout(ctx, CheckoutTextQuery{CheckoutID: id, Query: dormantMarker("dormant-wt")})
	require.NoError(t, err)
	require.True(t, served, "a routed checkout with no coordinator answered that nothing indexes it")
	assert.Equal(t, []string{"marker.go"}, grepPaths(matches))
	assert.True(t, f.lc.coordinatorRegistered(id), "the search left the coordinator it started running")
}

// Above the live-coordinator cap the search still answers: the cap parks an
// idle checkout to make room and never refuses an activation, and a checkout
// a search just used is protected from that park.
func TestDormantRoutedCheckoutSearchAboveTheCoordinatorCap(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ids := dormantRoutedFamily(t, f, CoordinatorLimits{Parking: true, MaxLive: 1}, "cap-a", "cap-b")
	a, b := ids[0], ids[1]

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	search := func(id, name string) {
		t.Helper()
		matches, served, err := f.lc.GrepCheckout(ctx, CheckoutTextQuery{CheckoutID: id, Query: dormantMarker(name)})
		require.NoError(t, err)
		require.True(t, served, "the search of %s was not served", name)
		require.Equal(t, []string{"marker.go"}, grepPaths(matches), "the search of %s", name)
	}

	search(a, "cap-a")
	f.clock.advance(coordinatorParkProtect / 2)
	search(b, "cap-b")
	assert.Equal(t, 2, f.lc.LiveCoordinators(""), "the cap of 1 refused neither search's activation")
	assert.Empty(t, f.lc.parkOverCap(ctx), "both checkouts served a search inside the protection window")

	// a ages out of the protection window; b, used later, does not.
	f.clock.advance(coordinatorParkProtect/2 + time.Second)
	require.Eventually(t, func() bool {
		return slices.Contains(f.lc.parkOverCap(ctx), a)
	}, 20*time.Second, 10*time.Millisecond, "the cap never parked the least recently used checkout")
	require.True(t, f.lc.checkoutParked(a))
	require.True(t, f.lc.coordinatorRegistered(b), "the protected checkout was parked")

	// The parked checkout answers its next search the same way.
	search(a, "cap-a")
	assert.True(t, f.lc.coordinatorRegistered(a))
}
