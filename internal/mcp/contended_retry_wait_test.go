//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func contendedReadStack(t *testing.T, contended bool) (*viewStack, context.Context) {
	t.Helper()
	stack := newViewStack(t)
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	stack.srv.routeBuildContended = func(id string) bool {
		require.Equal(t, viewTestWorktree, id)
		return contended
	}
	return stack, WithSessionCWD(WithSessionID(t.Context(), viewTestSession), stack.repoRoot)
}

// While builds queue for the lane, a refused read is retried far faster than
// its route can appear. The refusal is held back, and says the same.
func TestReadHoldsItsRefusalBackWhileBuildsQueue(t *testing.T) {
	refusal := func(contended bool, selector graphview.Selector) (string, time.Duration) {
		stack, ctx := contendedReadStack(t, contended)
		if selector.Path != "" {
			selector.Path = stack.worktreeRoot
		}
		started := time.Now()
		view, err := stack.srv.resolveRequestView(ctx, selector, requestViewPolicy{})
		view.close()
		require.Equal(t, graphview.CodeViewBuilding, graphview.CodeOf(err))
		return err.Error(), time.Since(started)
	}
	atOnce, _ := refusal(false, explicitWorktreeSelector)
	for _, selector := range []graphview.Selector{explicitWorktreeSelector, {Kind: graphview.SelectorWorktree, Path: "worktree"}} {
		held, waited := refusal(true, selector)
		require.Equal(t, atOnce, held)
		require.GreaterOrEqual(t, waited, contendedRetryWaitCap)
	}
	require.Empty(t, contendedRetryWaiters)
}

// A route published during the wait answers the read instead of refusing it.
func TestReadIsAnsweredByARoutePublishedDuringItsWait(t *testing.T) {
	stack, ctx := contendedReadStack(t, true)
	stack.srv.routeBuildContended = func(string) bool {
		require.NoError(t, stack.store.Catalog().UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
			CheckoutID: viewTestWorktree, GraphID: stack.graphID,
			CommitGenerationID: stack.commit, DirtyGenerationID: stack.dirty, State: store_sqlite.RouteActive,
		}))
		return true
	}
	view, err := stack.srv.resolveRequestView(ctx, explicitWorktreeSelector, requestViewPolicy{})
	require.NoError(t, err)
	defer view.close()
	require.True(t, view.routed())
	require.True(t, view.rider.Exact)
	require.Equal(t, viewTestWorktree, view.rider.CheckoutID)
}

// The wait never spends a request's last second, and a full set of waiting
// reads refuses the next one at once.
func TestReadRouteWaitIsBounded(t *testing.T) {
	stack, ctx := contendedReadStack(t, true)
	resolve := func(ctx context.Context) time.Duration {
		started := time.Now()
		view, err := stack.srv.resolveRequestView(ctx, explicitWorktreeSelector, requestViewPolicy{})
		view.close()
		require.Equal(t, graphview.CodeViewBuilding, graphview.CodeOf(err))
		return time.Since(started)
	}
	short, cancel := context.WithTimeout(ctx, contendedRetryWaitMargin)
	defer cancel()
	require.Less(t, resolve(short), contendedRetryWaitCap)

	for range cap(contendedRetryWaiters) {
		contendedRetryWaiters <- struct{}{}
	}
	defer func() {
		for range cap(contendedRetryWaiters) {
			<-contendedRetryWaiters
		}
	}()
	require.Less(t, resolve(ctx), contendedRetryWaitCap)
}

// A status reply that only repeats "pending" is held back while builds queue,
// and leaves as soon as the graph is published.
func TestPendingBatchStatusIsHeldBackOnlyWhileBuildsQueue(t *testing.T) {
	pending := batchTransactionReceipt{
		CheckoutID: viewTestWorktree, Status: "committed", DiskStatus: "committed", GraphStatus: "pending",
		Files: []batchTransactionFile{{ReindexReceipt: "ticket"}},
	}
	with := func(change func(*batchTransactionReceipt)) batchTransactionReceipt {
		receipt := pending
		change(&receipt)
		return receipt
	}
	for _, tc := range []struct {
		name      string
		receipt   batchTransactionReceipt
		idle      bool
		published bool
		waits     bool
		full      bool
	}{
		{name: "pending", receipt: pending, waits: true, full: true},
		{name: "published meanwhile", receipt: pending, published: true, waits: true},
		{name: "no queue", receipt: pending, idle: true},
		{name: "graph fresh", receipt: with(func(r *batchTransactionReceipt) { r.GraphStatus = "fresh" })},
		{name: "not on disk yet", receipt: with(func(r *batchTransactionReceipt) { r.Status, r.DiskStatus = "prepared", "unknown" })},
		{name: "primary checkout", receipt: with(func(r *batchTransactionReceipt) { r.CheckoutID = "" })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ticket := &mutationReceipt{done: make(chan struct{})}
			if tc.published {
				close(ticket.done)
			}
			s := &Server{routeBuildContended: func(string) bool { return !tc.idle }}
			s.mutationReceipts.Store("ticket", ticket)
			started := time.Now()
			require.Equal(t, tc.waits, s.awaitPendingBatchStatus(t.Context(), tc.receipt))
			if tc.full {
				require.GreaterOrEqual(t, time.Since(started), contendedRetryWaitCap)
			} else {
				require.Less(t, time.Since(started), contendedRetryWaitCap)
			}
			require.Empty(t, contendedRetryWaiters)
		})
	}
}
