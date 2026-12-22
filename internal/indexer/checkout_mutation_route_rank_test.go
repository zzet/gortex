//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// An edit gets its refresh ticket only once it is on disk. Ranked by ticket
// alone, the rebuild of an acknowledged edit went ahead of the build another
// edit was still waiting for, and that edit waited out every such rebuild.
func TestWaitingMutationsBuildBeforeRebuildsOfAcknowledgedEdits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		waiting bool
		want    []string
	}{
		{name: "no edit waits", want: []string{"acknowledged", "first", "second"}},
		{name: "edits wait", waiting: true, want: []string{"first", "second", "acknowledged"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := NewViewBuildGate()
			// A slow machine must not turn the order into one of arrival.
			gate.interactiveStarvation = time.Hour
			gate.Open()
			release, err := gate.Acquire(t.Context(), ViewBuildBackground)
			require.NoError(t, err)
			defer release()

			lifecycle := &CheckoutLifecycle{}
			entered := make(chan string, len(tc.want))
			cycles := map[string]func(){}
			for i, name := range []string{"first", "second", "acknowledged"} {
				c, cancel := startCheckoutSelectionCycle(t, gate, entered, name, true, func(c *CheckoutCoordinator) {
					c.mutationWaiting = func() bool { return lifecycle.MutationRouteWaiting(name) }
				})
				awaitCheckoutSelectionQueues(t, gate, i+1, 0)
				if name == "acknowledged" {
					c.ticketDemand.Store(time.Now().UnixNano())
				} else if tc.waiting {
					defer lifecycle.BeginMutationRouteWait(name)()
				}
				cycles[name] = func() { cancel(); awaitCheckoutSelectionStopped(t, c) }
			}
			release()
			for _, name := range tc.want {
				awaitCheckoutSelectionName(t, entered, name)
				cycles[name]()
			}
		})
	}
}

func TestMutationRouteWaitRanksTheLifecyclesCoordinator(t *testing.T) {
	f := newFamilyFixture(t, "mutation-route-rank")
	defer f.close()
	checkoutID := f.automatic.CheckoutID
	checkout, found, err := f.catalog.GetCheckout(t.Context(), checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	f.lc.ensureCoordinator(t.Context(), f.primaryGraph, checkout)
	f.lc.coordMu.Lock()
	c := f.lc.coordinators[checkoutID]
	f.lc.coordMu.Unlock()
	require.NotNil(t, c)

	require.NotEqual(t, int64(math.MaxInt64), c.laneRank())
	endFirst := f.lc.BeginMutationRouteWait(checkoutID)
	endSecond := f.lc.BeginMutationRouteWait(checkoutID)
	endOther := f.lc.BeginMutationRouteWait("another checkout")
	defer endOther()
	endFirst()
	endFirst()
	require.Equal(t, int64(math.MaxInt64), c.laneRank(), "a second edit still waits for this checkout")
	endSecond()
	require.NotEqual(t, int64(math.MaxInt64), c.laneRank())
}
