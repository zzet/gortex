package indexer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	tl.capState.searchActivatable = func(_ context.Context, id string) bool {
		for _, candidate := range activatable {
			if candidate == id {
				return true
			}
		}
		return false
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

	expired := searchWaitExpired(context.Background())
	assert.True(t, strings.Contains(expired, unparkSearchWait.String()),
		"the wait's own bound is named when it, not the caller, ended the wait: %q", expired)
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
