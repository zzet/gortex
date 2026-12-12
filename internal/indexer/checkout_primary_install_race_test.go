package indexer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graphview"
)

// A primary move leaves each dependent with exactly one coordinator: the one
// its rehome built over the new primary. These tests cover the two installs
// that could otherwise land beside it.

// registerMoveTarget registers a second worktree of the family's repository as
// a dedicated graph, which SetPrimary can move the primary to.
func registerMoveTarget(t *testing.T, f *familyFixture, name string) string {
	t.Helper()
	tracked, err := f.lc.Register(context.Background(), config.RepoEntry{Path: f.worktreeOf(f.main, name)}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	return tracked.GraphID
}

// An activation admitted before the move fences the dependent builds its
// coordinator without a lock. By the time it installs, the move has dropped
// the dependent's coordinators. The install reads the fence again and gives
// way, so the move's rehome installs the only coordinator, and the search that
// asked for the activation answers with the move's reason.
func TestActivationAdmittedBeforeAPrimaryMoveDoesNotInstallDuringIt(t *testing.T) {
	f := newFamilyFixture(t, "lateinstall")
	defer f.close()
	ctx := context.Background()

	target := registerMoveTarget(t, f, "lateinstall-alt")
	id := f.automatic.CheckoutID
	f.runCoordinator(id)
	f.lc.dropCoordinator(id)
	route, found := f.routeOf(id)
	require.True(t, found)
	require.True(t, graphview.RouteReady(route), "the dependent must stay routed with no coordinator")
	// The search's own bound must not end the wait before the move begins.
	f.lc.SetSearchActivationWait(time.Minute)

	built := make(chan *CheckoutCoordinator, 1)
	releaseBuilt := make(chan struct{})
	var heldOnce, releaseBuiltOnce sync.Once
	letBuiltGo := func() { releaseBuiltOnce.Do(func() { close(releaseBuilt) }) }
	savedBuilt := coordinatorBuiltBeforeInstall
	coordinatorBuiltBeforeInstall = func(checkoutID string, coordinator *CheckoutCoordinator) {
		if checkoutID != id {
			return
		}
		hold := false
		heldOnce.Do(func() {
			built <- coordinator
			hold = true
		})
		if hold {
			<-releaseBuilt
		}
	}
	t.Cleanup(func() { coordinatorBuiltBeforeInstall = savedBuilt })

	moveHeld := make(chan struct{})
	releaseMove := make(chan struct{})
	var releaseMoveOnce sync.Once
	letMoveGo := func() { releaseMoveOnce.Do(func() { close(releaseMove) }) }
	savedMove := setPrimaryDependentsDropped
	setPrimaryDependentsDropped = func() {
		close(moveHeld)
		<-releaseMove
	}
	t.Cleanup(func() { setPrimaryDependentsDropped = savedMove })
	defer letBuiltGo()
	defer letMoveGo()

	type answered struct {
		answer CheckoutTextAnswer
		err    error
	}
	searched := make(chan answered, 1)
	go func() {
		answer, err := f.lc.SearchCheckoutText(ctx, CheckoutTextQuery{CheckoutID: id, Query: "package"})
		searched <- answered{answer, err}
	}()
	var overtaken *CheckoutCoordinator
	select {
	case overtaken = <-built:
	case <-time.After(30 * time.Second):
		t.Fatal("the search's activation never built its coordinator")
	}

	var result SetPrimaryResult
	var moveErr error
	moved := make(chan struct{})
	go func() {
		defer close(moved)
		result, moveErr = f.lc.SetPrimary(ctx, target)
	}()
	// Runs before f.close, so a failed assertion never leaves either side held.
	defer func() {
		letBuiltGo()
		letMoveGo()
		<-moved
	}()
	select {
	case <-moveHeld:
	case <-moved:
		require.NoError(t, moveErr)
		t.Fatal("SetPrimary finished without reaching the window after the drops")
	case <-time.After(30 * time.Second):
		t.Fatal("SetPrimary never reached the window after the drops")
	}

	// The waiting search reads the fence the move holds.
	var got answered
	select {
	case got = <-searched:
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting search never answered")
	}
	require.NoError(t, got.err)
	assert.False(t, got.answer.Served)
	assert.Equal(t, searchStopPrimaryMoving, got.answer.Unserved)

	// The activation the move overtook now reaches its install.
	letBuiltGo()
	require.Eventually(t, func() bool {
		f.lc.coordMu.Lock()
		defer f.lc.coordMu.Unlock()
		_, activating := f.lc.coordinatorActivating[id]
		return !activating
	}, 30*time.Second, 10*time.Millisecond, "the overtaken activation never finished")
	assert.False(t, f.lc.coordinatorRegistered(id), "an activation admitted before the move installed a coordinator during it")
	assert.Zero(t, f.lc.LiveCoordinators(""))
	assert.False(t, overtaken.Running(), "the refused coordinator was left running")

	letMoveGo()
	<-moved
	require.NoError(t, moveErr)
	assert.Equal(t, []string{id}, result.Rebuilt)
	assert.Empty(t, result.Stale)
	f.lc.coordMu.Lock()
	rehomed := f.lc.coordinators[id]
	f.lc.coordMu.Unlock()
	require.NotNil(t, rehomed, "the rehome installs the dependent's coordinator")
	assert.NotSame(t, overtaken, rehomed)
	assert.Equal(t, 1, f.lc.LiveCoordinators(f.familyID))
}

// A coordinator that lands between the rehome's stop and its install takes the
// slot, and the rebuilt coordinator is closed. The move reports that checkout
// as stale with an error, never as rebuilt.
func TestSetPrimaryReportsARehomeWhoseInstallLostTheRace(t *testing.T) {
	f := newFamilyFixture(t, "lostinstall")
	defer f.close()
	ctx := context.Background()

	target := registerMoveTarget(t, f, "lostinstall-alt")
	id := f.automatic.CheckoutID
	f.runCoordinator(id)

	// A path that does not read the fence (a transition's own install) puts a
	// coordinator in the slot inside the window.
	var intruder *CheckoutCoordinator
	saved := rehomeBeforeInstall
	rehomeBeforeInstall = func(checkoutID string) {
		if checkoutID != id || intruder != nil {
			return
		}
		checkout, found, err := f.catalog.GetCheckout(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		coordinator, err := f.lc.buildCoordinator(ctx, target, checkout)
		require.NoError(t, err)
		require.NotNil(t, coordinator)
		require.True(t, f.lc.installCoordinator(id, coordinator))
		intruder = coordinator
	}
	t.Cleanup(func() { rehomeBeforeInstall = saved })

	result, err := f.lc.SetPrimary(ctx, target)
	require.NoError(t, err)
	require.NotNil(t, intruder, "the rehome never reached its install")
	assert.Empty(t, result.Rebuilt)
	assert.Equal(t, []string{id}, result.Stale)
	require.Len(t, result.Errors, 1)
	assert.ErrorIs(t, result.Errors[0], errRehomeInstallRaced)
	f.lc.coordMu.Lock()
	registered := f.lc.coordinators[id]
	f.lc.coordMu.Unlock()
	assert.Same(t, intruder, registered, "the coordinator that won the slot stays registered")
}
