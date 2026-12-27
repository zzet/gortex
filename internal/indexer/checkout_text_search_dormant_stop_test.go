package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A search never fights a deliberate stop. Each test leaves a routed checkout
// with no coordinator in the state one kind of stop leaves it in, and checks
// that the search answers at once with the stop's reason and starts nothing.

// recordSearchActivations counts the activations a search asks for, still
// handing each to the real fence-aware activation.
func recordSearchActivations(t *testing.T) *int {
	t.Helper()
	asked := 0
	saved := activateForTextSearch
	activateForTextSearch = func(l *CheckoutLifecycle, id, reason string) bool {
		asked++
		return saved(l, id, reason)
	}
	t.Cleanup(func() { activateForTextSearch = saved })
	return &asked
}

// searchStopped runs one search and checks that it was refused with want and
// that nothing was asked to start or is starting.
func searchStopped(t *testing.T, f *lifecycleFixture, asked *int, id, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	before := *asked
	started := time.Now()
	answer, err := f.lc.SearchCheckoutText(ctx, CheckoutTextQuery{CheckoutID: id, Query: dormantMarker("stop-wt")})
	require.NoError(t, err)
	assert.False(t, answer.Served)
	assert.Equal(t, want, answer.Unserved)
	assert.Less(t, time.Since(started), checkoutTextResumeWait, "a stopped checkout answers at once")
	assert.Equal(t, before, *asked, "a stopped checkout is not activated")
	f.lc.coordMu.Lock()
	_, activating := f.lc.coordinatorActivating[id]
	f.lc.coordMu.Unlock()
	assert.False(t, activating)
	assert.False(t, f.lc.coordinatorRegistered(id))
	assert.Zero(t, f.lc.LiveCoordinators(""))
}

// setCheckoutState rewrites one checkout's state the way the stop flows do.
func setCheckoutState(t *testing.T, f *lifecycleFixture, id string, state store_sqlite.CheckoutState) {
	t.Helper()
	ctx := context.Background()
	checkout, found, err := f.catalog.GetCheckout(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.catalog.UpdateCheckoutState(ctx, store_sqlite.UpdateCheckoutStateRequest{
		CheckoutID:    id,
		Incarnation:   checkout.Incarnation,
		State:         state,
		DesiredMode:   checkout.DesiredMode,
		EffectiveMode: checkout.EffectiveMode,
		LastSeen:      checkout.LastSeen,
	}))
}

func TestSearchDoesNotStartARetiringCheckout(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "stop-wt")[0]
	asked := recordSearchActivations(t)

	// The row a primary-closure retirement writes before it tears anything down.
	setCheckoutState(t, f, id, store_sqlite.CheckoutStatePrimaryClosureRetiring)
	searchStopped(t, f, asked, id, searchStopRetiring)

	// The repository's admission fence, which its cleanup holds in memory while
	// the row may still read ready.
	setCheckoutState(t, f, id, store_sqlite.CheckoutStateReady)
	route, found := f.routeOf(id)
	require.True(t, found)
	f.lc.repositoryAdmissionMu.Lock()
	if f.lc.repositoryClosing == nil {
		f.lc.repositoryClosing = map[string]*graphview.RepositoryDrain{}
	}
	f.lc.repositoryClosing[route.GraphID] = &graphview.RepositoryDrain{}
	f.lc.repositoryAdmissionMu.Unlock()
	defer func() {
		f.lc.repositoryAdmissionMu.Lock()
		delete(f.lc.repositoryClosing, route.GraphID)
		f.lc.repositoryAdmissionMu.Unlock()
	}()
	searchStopped(t, f, asked, id, searchStopRetiring)
}

// A primary move drops every dependent's coordinator before it fences the
// family, and rehomes each at the end; the search fence covers the whole move.
func TestSearchDoesNotStartACheckoutWhosePrimaryIsMoving(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "stop-wt")[0]
	asked := recordSearchActivations(t)

	release := f.lc.fenceActivation([]string{id}, searchStopPrimaryMoving)
	searchStopped(t, f, asked, id, searchStopPrimaryMoving)
	// The fence is read where the activation is admitted, so a search that
	// passed its first check before the fence still cannot start one.
	assert.False(t, f.lc.activateForSearch(id, "test"), "a fenced checkout's activation was admitted")
	assert.False(t, f.lc.coordinatorRegistered(id))

	// Once the move is over, restarting the checkout is the default again.
	release()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	answer, err := f.lc.SearchCheckoutText(ctx, CheckoutTextQuery{CheckoutID: id, Query: dormantMarker("stop-wt")})
	require.NoError(t, err)
	assert.True(t, answer.Served, "unserved after the fence lifted: %s", answer.Unserved)
}

func TestSearchDoesNotStartAnUntrackedCheckout(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "stop-wt")[0]
	asked := recordSearchActivations(t)

	// Being untracked: the row a forget writes first.
	setCheckoutState(t, f, id, store_sqlite.CheckoutStateForgetting)
	searchStopped(t, f, asked, id, searchStopUntracking)
	setCheckoutState(t, f, id, store_sqlite.CheckoutStateReady)

	// Untracked: the real flow retires the family, rows and routes.
	ctx := context.Background()
	result, err := f.lc.Untrack(ctx, filepath.Join(f.dir, "dormant-main"))
	require.NoError(t, err)
	if result.Pending {
		finishRepositoryCleanup(t, f.lc, result.Prefix)
	}
	searchStopped(t, f, asked, id, searchStopUntracked)
}

func TestSearchDoesNotStartACheckoutWhileShuttingDown(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	id := dormantRoutedFamily(t, f, CoordinatorLimits{}, "stop-wt")[0]
	asked := recordSearchActivations(t)

	f.lc.Cancel()
	searchStopped(t, f, asked, id, searchUnservedClosing)
}

// SetPrimary drops every dependent's coordinator before it moves the primary
// and rehomes each dependent at the end. Held in that window, a search on a
// dependent gives way to the move instead of starting a coordinator over the
// old primary.
func TestSetPrimaryFencesSearchWhileItsDependentsAreDropped(t *testing.T) {
	f := newFamilyFixture(t, "movefence")
	defer f.close()
	ctx := context.Background()

	candidate := f.worktreeOf(f.main, "movefence-alt")
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: candidate}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	id := f.automatic.CheckoutID
	f.runCoordinator(id)
	route, found := f.routeOf(id)
	require.True(t, found)
	require.True(t, graphview.RouteReady(route), "the dependent must stay routed while it has no coordinator")
	asked := recordSearchActivations(t)

	held := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }
	saved := setPrimaryDependentsDropped
	setPrimaryDependentsDropped = func() {
		close(held)
		<-release
	}
	t.Cleanup(func() { setPrimaryDependentsDropped = saved })

	var result SetPrimaryResult
	var moveErr error
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result, moveErr = f.lc.SetPrimary(ctx, tracked.GraphID)
	}()
	// Runs before f.close, so a failed assertion never leaves the move blocked.
	defer func() {
		letGo()
		<-finished
	}()

	select {
	case <-held:
	case <-finished:
		require.NoError(t, moveErr)
		t.Fatal("SetPrimary finished without reaching the window after the drops")
	case <-time.After(30 * time.Second):
		t.Fatal("SetPrimary never reached the window after the drops")
	}
	require.False(t, f.lc.coordinatorRegistered(id), "the move dropped the dependent's coordinator")
	searchStopped(t, f.lifecycleFixture, asked, id, searchStopPrimaryMoving)

	letGo()
	<-finished
	require.NoError(t, moveErr)
	assert.Equal(t, []string{id}, result.Rebuilt)
	assert.Zero(t, *asked, "the move's own rehome is not a search activation")
	assert.True(t, f.lc.coordinatorRegistered(id), "the rehome installs the dependent's coordinator")
	f.lc.coordMu.Lock()
	_, fenced := f.lc.capState.activationFences[id]
	f.lc.coordMu.Unlock()
	assert.False(t, fenced, "the fence lifts when the move ends")
}
