package indexer

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// The route publishes at t=0 and its base 200 ms later. The wait returns at
// the first check after the base lands. It gives up at its own bound, or
// earlier at the edit's deadline.
func TestAwaitRouteSettledWaitsForTheBaseAfterTheRoute(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name     string
		baseAt   time.Duration // 0: the base never lands
		deadline time.Duration // 0: no edit deadline
		want     bool
		wantAt   time.Duration
	}{
		{name: "base_lands_after_route", baseAt: 200 * ms, want: true, wantAt: 200 * ms},
		{name: "base_never_lands", wantAt: checkoutRouteSettleWait},
		{name: "edit_deadline_first", baseAt: 1500 * ms, deadline: 500 * ms, wantAt: 500 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				start := time.Now()
				checks := 0
				got := awaitRouteSettled(ctx, checkoutRouteSettleWait, checkoutRouteSettlePoll, func(context.Context) bool {
					checks++
					return tc.baseAt > 0 && time.Since(start) >= tc.baseAt
				})
				require.Equal(t, tc.want, got)
				require.Equal(t, tc.wantAt, time.Since(start))
				// One check per poll, starting at once. At the bound the tick
				// and the deadline fire together, so a last check may run.
				ticks := int(tc.wantAt / checkoutRouteSettlePoll)
				if tc.want {
					require.Equal(t, ticks+1, checks)
				} else {
					require.Contains(t, []int{ticks, ticks + 1}, checks)
				}
			})
		})
	}
}

// A coherent route settles at once; an unknown checkout does not wait.
func TestAwaitCheckoutRouteSettledReadsTheCatalogRoute(t *testing.T) {
	f := newCoordinatorFixture(t)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	l := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	start := time.Now()
	require.True(t, l.AwaitCheckoutRouteSettled(t.Context(), f.checkoutID))
	require.Less(t, time.Since(start), checkoutRouteSettleWait)
	require.False(t, l.AwaitCheckoutRouteSettled(t.Context(), "unknown-checkout"))
}
