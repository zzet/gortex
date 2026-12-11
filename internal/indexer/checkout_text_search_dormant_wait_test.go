package indexer

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// The bounded wait a search runs for a checkout with no coordinator, on a bare
// lifecycle: which checkouts it starts, and that every way it can fail ends
// before the bound when nothing can arrive, inside the caller's deadline, and
// with a reason.

// dormantWaitLifecycle is a cap test lifecycle whose catalog reads say only
// the named checkouts may be started by a search, and whose activations are
// recorded and handled by activate.
func dormantWaitLifecycle(t *testing.T, activatable []string, activate func(*CheckoutLifecycle, string) bool) (*capTestLifecycle, *[]string) {
	t.Helper()
	tl := newCapTestLifecycle(t, 1)
	tl.capState.searchAdmission = func(_ context.Context, id string) (bool, string) {
		return slices.Contains(activatable, id), ""
	}
	var asked []string
	saved := activateParkedCheckout
	activateParkedCheckout = func(l *CheckoutLifecycle, id, reason string) bool {
		asked = append(asked, id+": "+reason)
		return activate(l, id)
	}
	t.Cleanup(func() { activateParkedCheckout = saved })
	return tl, &asked
}

func TestSearchWaitStartsOnlyARoutedCheckoutWithNoCoordinator(t *testing.T) {
	c := &CheckoutCoordinator{checkoutID: "dormant"}
	tl, asked := dormantWaitLifecycle(t, []string{"dormant"}, func(l *CheckoutLifecycle, id string) bool {
		l.coordMu.Lock()
		l.coordinators[id] = c
		l.coordMu.Unlock()
		return true
	})

	coordinator, why := tl.awaitSearchCoordinator(context.Background(), "unrouted")
	assert.Nil(t, coordinator)
	assert.Empty(t, why, "a checkout a search does not start keeps the plain answer")
	assert.Empty(t, *asked, "a checkout without a ready route is not started by a search")

	got := make(chan *CheckoutCoordinator, 1)
	go func() {
		coordinator, _ := tl.awaitSearchCoordinator(context.Background(), "dormant")
		got <- coordinator
	}()
	select {
	case <-got:
		t.Fatal("returned before the started coordinator sampled the working copy")
	case <-time.After(50 * time.Millisecond):
	}
	c.noteDirtyFingerprint("fp")
	select {
	case returned := <-got:
		assert.Same(t, c, returned)
	case <-time.After(5 * time.Second):
		t.Fatal("the first sample did not release the wait")
	}
	assert.Equal(t, []string{"dormant: search of a routed checkout with no coordinator"}, *asked)
}

func TestSearchWaitEndsAtOnceWhenTheStartLeavesNoCoordinator(t *testing.T) {
	// Accepted, but the build found nothing to start: no coordinator, and no
	// activation left in flight.
	tl, asked := dormantWaitLifecycle(t, []string{"gone", "broken"}, func(*CheckoutLifecycle, string) bool { return true })
	tl.coordinatorStartFailures = map[string]CoordinatorStartFailure{"broken": {CheckoutID: "broken", Reason: "boom"}}

	started := time.Now()
	coordinator, why := tl.awaitSearchCoordinator(context.Background(), "gone")
	assert.Nil(t, coordinator)
	assert.Equal(t, searchUnservedNotUp, why)
	_, why = tl.awaitSearchCoordinator(context.Background(), "broken")
	assert.Equal(t, searchUnservedNotUp+": boom", why, "a recorded start failure is the reason")
	assert.Less(t, time.Since(started), unparkSearchWait, "nothing could arrive, so neither search waited out the bound")
	assert.Len(t, *asked, 2)
}

func TestSearchWaitIsBoundedByTheCallersDeadline(t *testing.T) {
	// The activation stays in flight and never installs anything.
	tl, _ := dormantWaitLifecycle(t, []string{"slow"}, func(l *CheckoutLifecycle, id string) bool {
		l.coordMu.Lock()
		l.coordinatorActivating[id] = struct{}{}
		l.coordMu.Unlock()
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	coordinator, why := tl.awaitSearchCoordinator(ctx, "slow")
	assert.Nil(t, coordinator)
	assert.Equal(t, searchUnservedDeadline, why)
	assert.Less(t, time.Since(started), unparkSearchWait)

	// With no caller deadline the search's own bound ends it, and is named.
	tl.SetSearchActivationWait(100 * time.Millisecond)
	_, why = tl.awaitSearchCoordinator(context.Background(), "slow")
	assert.True(t, strings.Contains(why, "after 100ms"), "the wait's own bound is named: %q", why)
	assert.Less(t, time.Since(started), unparkSearchWait)
}

// A negative wait, which fixtures with nothing to start set, turns the
// start-and-wait off: the search answers at once and starts nothing.
func TestSearchActivationWaitOffStartsNothing(t *testing.T) {
	tl, asked := dormantWaitLifecycle(t, []string{"dormant"}, func(*CheckoutLifecycle, string) bool { return true })
	tl.SetSearchActivationWait(-1)
	coordinator, why := tl.awaitSearchCoordinator(context.Background(), "dormant")
	assert.Nil(t, coordinator)
	assert.Empty(t, why)
	assert.Empty(t, *asked)

	tl.SetSearchActivationWait(0)
	bound, on := tl.searchActivationWait()
	assert.True(t, on)
	assert.Equal(t, unparkSearchWait, bound, "zero restores the default")
}

func TestSearchWaitSaysTheDaemonIsClosing(t *testing.T) {
	tl, _ := dormantWaitLifecycle(t, []string{"refused", "pending"}, func(l *CheckoutLifecycle, id string) bool {
		if id == "refused" {
			return false
		}
		l.coordMu.Lock()
		l.coordinatorActivating[id] = struct{}{}
		l.coordinatorClosing = true
		l.coordMu.Unlock()
		return true
	})
	_, why := tl.awaitSearchCoordinator(context.Background(), "refused")
	assert.Equal(t, searchUnservedClosing, why, "an activation the lifecycle refused")
	started := time.Now()
	_, why = tl.awaitSearchCoordinator(context.Background(), "pending")
	assert.Equal(t, searchUnservedClosing, why, "a lifecycle that began closing during the wait")
	assert.Less(t, time.Since(started), unparkSearchWait)
}

// A stop that fences the checkout while the search waits for the coordinator
// it asked for wins: the wait ends with the stop's reason, not a coordinator.
func TestSearchWaitGivesWayToAStopThatLandsMidWait(t *testing.T) {
	asked := make(chan struct{})
	tl, _ := dormantWaitLifecycle(t, []string{"moving"}, func(l *CheckoutLifecycle, id string) bool {
		l.coordMu.Lock()
		l.coordinatorActivating[id] = struct{}{}
		l.coordMu.Unlock()
		close(asked)
		return true
	})
	got := make(chan string, 1)
	go func() {
		_, why := tl.awaitSearchCoordinator(context.Background(), "moving")
		got <- why
	}()
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the search never asked for the coordinator")
	}
	release := tl.fenceSearchActivation([]string{"moving"}, searchStopPrimaryMoving)
	defer release()
	select {
	case why := <-got:
		assert.Equal(t, searchStopPrimaryMoving, why)
	case <-time.After(unparkSearchWait / 2):
		t.Fatal("the wait did not give way to the stop")
	}
}

func TestCheckoutSearchStopNamesEveryStoppingRow(t *testing.T) {
	ready := store_sqlite.Checkout{
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeAutomatic,
		EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}
	with := func(edit func(*store_sqlite.Checkout)) store_sqlite.Checkout {
		row := ready
		edit(&row)
		return row
	}
	state := func(s store_sqlite.CheckoutState) store_sqlite.Checkout {
		return with(func(row *store_sqlite.Checkout) { row.State = s })
	}
	for name, tc := range map[string]struct {
		row  store_sqlite.Checkout
		want string
	}{
		"ready":              {ready, ""},
		"forgetting":         {state(store_sqlite.CheckoutStateForgetting), searchStopUntracking},
		"closure retiring":   {state(store_sqlite.CheckoutStatePrimaryClosureRetiring), searchStopRetiring},
		"removal grace":      {state(store_sqlite.CheckoutStateRemovalGrace), searchStopRemoved},
		"availability grace": {state(store_sqlite.CheckoutStateAvailabilityGrace), searchStopRemoved},
		"unavailable":        {state(store_sqlite.CheckoutStateUnavailable), searchStopRemoved},
		"demoting":           {state(store_sqlite.CheckoutStateDemoting), searchStopDemoting},
		"reconciling":        {state(store_sqlite.CheckoutStateReconciling), searchStopModeChanging},
		"transition": {with(func(row *store_sqlite.Checkout) { row.ActiveIntentTransitionID = "t1" }),
			searchStopModeChanging},
		"promotion pending": {with(func(row *store_sqlite.Checkout) { row.DesiredMode = store_sqlite.CheckoutModeDedicated }),
			searchStopModeChanging},
	} {
		assert.Equal(t, tc.want, checkoutSearchStop(tc.row), name)
	}
}

func TestSearchCheckoutTextCarriesTheUnservedReason(t *testing.T) {
	tl, _ := dormantWaitLifecycle(t, []string{"gone"}, func(*CheckoutLifecycle, string) bool { return true })
	answer, err := tl.SearchCheckoutText(context.Background(), CheckoutTextQuery{CheckoutID: "gone", Query: "x"})
	require.NoError(t, err)
	assert.False(t, answer.Served)
	assert.Empty(t, answer.Matches)
	assert.Equal(t, searchUnservedNotUp, answer.Unserved)

	matches, served, err := tl.GrepCheckout(context.Background(), CheckoutTextQuery{CheckoutID: "gone", Query: "x"})
	require.NoError(t, err)
	assert.False(t, served)
	assert.Empty(t, matches)
}
