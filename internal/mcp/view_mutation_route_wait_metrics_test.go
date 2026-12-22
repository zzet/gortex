//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// The route-wait counter is how a benchmark proves an edit entered
// awaitMutationRoute at all, and how it ended. The keys are spelled out
// because they are what the status payload carries.
const routeWaitSeconds = "views_mutation_route_wait_seconds"

var explicitWorktreeSelector = graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: viewTestWorktree}

func routeWaitOutcomeKey(outcome string) string {
	return "views_mutation_route_wait_total{outcome=" + outcome + "}"
}

func routeWaitDeltas(before, after viewmetrics.Snapshot) map[string]int64 {
	out := map[string]int64{}
	for _, outcome := range []string{"routed", "timed_out", "cancelled", "error"} {
		key := routeWaitOutcomeKey(outcome)
		if delta := after.Counters[key] - before.Counters[key]; delta != 0 {
			out[key] = delta
		}
	}
	if delta := after.Durations[routeWaitSeconds].Count - before.Durations[routeWaitSeconds].Count; delta != 0 {
		out[routeWaitSeconds+"|count"] = delta
	}
	return out
}

// A read refused at once on the same rebuilding route never enters the wait,
// so it is not counted: only a source mutation waits for its route.
func TestMutationRouteWaitIsCountedByOutcome(t *testing.T) {
	shortenMutationRouteWait(t, 10*time.Millisecond)
	activate := func(stack *viewStack) error {
		return stack.store.Catalog().UpsertCheckoutRoute(context.Background(), store_sqlite.CheckoutRoute{
			CheckoutID: viewTestWorktree, GraphID: stack.graphID,
			CommitGenerationID: stack.commit, DirtyGenerationID: stack.dirty, State: store_sqlite.RouteActive,
		})
	}
	counted := func(outcome string) map[string]int64 {
		return map[string]int64{routeWaitOutcomeKey(outcome): 1, routeWaitSeconds + "|count": 1}
	}
	for _, tc := range []struct {
		name    string
		policy  requestViewPolicy
		timeout time.Duration
		// entered runs once the request is inside the wait.
		entered func(t *testing.T, stack *viewStack, cancel context.CancelFunc)
		want    map[string]int64
	}{
		{
			name:    "routed",
			policy:  requestViewPolicy{awaitRoute: true},
			timeout: 10 * time.Second,
			entered: func(t *testing.T, stack *viewStack, _ context.CancelFunc) { require.NoError(t, activate(stack)) },
			want:    counted("routed"),
		},
		{
			name:    "cancelled",
			policy:  requestViewPolicy{awaitRoute: true},
			timeout: 10 * time.Second,
			entered: func(_ *testing.T, _ *viewStack, cancel context.CancelFunc) { cancel() },
			want:    counted("cancelled"),
		},
		{
			// The wait leaves mutationRouteWaitMargin of the request's
			// deadline to the mutation, so it gives up 300 ms in.
			name:    "timed_out",
			policy:  requestViewPolicy{awaitRoute: true},
			timeout: mutationRouteWaitMargin + 300*time.Millisecond,
			entered: func(*testing.T, *viewStack, context.CancelFunc) {},
			want:    counted("timed_out"),
		},
		{
			name:    "read",
			timeout: 5 * time.Second,
			entered: func(t *testing.T, _ *viewStack, _ context.CancelFunc) { t.Error("a read entered the route wait") },
			want:    map[string]int64{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := newViewStack(t)
			routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
			ctx, cancel := context.WithTimeout(WithSessionCWD(WithSessionID(context.Background(), viewTestSession), stack.repoRoot), tc.timeout)
			defer cancel()
			stack.srv.mutationRouteWaitEntered = func(context.Context) {
				require.True(t, stack.srv.lifecycle.MutationRouteWaiting(viewTestWorktree), "the build lane cannot see the waiting mutation")
				tc.entered(t, stack, cancel)
			}

			before := viewmetrics.Read()
			view, err := stack.srv.resolveRequestView(ctx, explicitWorktreeSelector, tc.policy)
			view.close()
			if !tc.policy.awaitRoute {
				require.Equal(t, graphview.CodeViewBuilding, graphview.CodeOf(err), "the fixture's route is mid-rebuild")
			}
			require.Equal(t, tc.want, routeWaitDeltas(before, viewmetrics.Read()))
			require.False(t, stack.srv.lifecycle.MutationRouteWaiting(viewTestWorktree), "the finished wait still counts")
		})
	}
}

// A caller may name the worktree by its path instead of its ID. The wait must
// count for the checkout that path resolves to, or a later edit that names the
// same checkout by ID is built first.
func TestMutationRouteWaitByPathRanksTheResolvedCheckout(t *testing.T) {
	shortenMutationRouteWait(t, 10*time.Millisecond)
	stack := newViewStack(t)
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	checkout, found, err := stack.store.Catalog().GetCheckout(t.Context(), viewTestWorktree)
	require.NoError(t, err)
	require.True(t, found)
	ctx, cancel := context.WithTimeout(WithSessionCWD(WithSessionID(t.Context(), viewTestSession), stack.repoRoot), 10*time.Second)
	defer cancel()
	ctx = indexer.WithPublicationStamps(ctx)
	entered := false
	stack.srv.mutationRouteWaitEntered = func(ctx context.Context) {
		entered = true
		require.True(t, stack.srv.lifecycle.MutationRouteWaiting(viewTestWorktree), "the build lane cannot see the waiting mutation")
		require.Equal(t, viewTestWorktree, indexer.PublicationWaitFrom(ctx).CheckoutID)
		cancel()
	}
	view, err := stack.srv.resolveRequestView(ctx,
		graphview.Selector{Kind: graphview.SelectorWorktree, Path: checkout.RootPath}, requestViewPolicy{awaitRoute: true})
	view.close()
	require.Equal(t, graphview.CodeViewBuilding, graphview.CodeOf(err))
	require.True(t, entered, "the edit never waited for the route")
	require.False(t, stack.srv.lifecycle.MutationRouteWaiting(viewTestWorktree), "the finished wait still counts")
}
