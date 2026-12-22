//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParkedCheckoutSearcherBytesEndWithItsOwner(t *testing.T) {
	for _, action := range []string{"untrack", "close"} {
		t.Run(action, func(t *testing.T) {
			f := newFamilyFixture(t, "parked-text")
			defer f.close()
			ctx := t.Context()
			id := f.automatic.CheckoutID
			ticket, err := f.lc.RequestCheckoutRefresh(ctx, id, f.worktree)
			require.NoError(t, err)
			require.NoError(t, awaitCheckoutRefresh(t, ticket).Err)
			matches, served, err := f.lc.GrepCheckout(ctx, CheckoutTextQuery{CheckoutID: id, Query: "func A"})
			require.NoError(t, err)
			require.True(t, served)
			require.Len(t, matches, 1)

			original := lifecycleCoordinator(t, f.lc, id)
			original.textMu.Lock()
			fullSize := original.textIndex.ApproxIndexBytes()
			original.textMu.Unlock()
			require.Positive(t, fullSize)
			f.lc.dropCoordinator(id)
			require.False(t, original.Running())

			const parkedBytes = "views_checkout_searcher_parked_bytes"
			health, err := f.lc.ViewsHealth(ctx)
			require.NoError(t, err)
			require.Equal(t, fullSize, health.Counters[parkedBytes])

			if action == "untrack" {
				result, err := f.lc.Untrack(ctx, f.main)
				require.NoError(t, err)
				require.Equal(t, UntrackPlanPrimaryClosure, result.Plan)
				if result.Pending {
					finishRepositoryCleanup(t, f.lc, f.mainPrefix)
				}
			} else {
				require.NoError(t, f.lc.Close())
			}
			health, err = f.lc.ViewsHealth(ctx)
			require.NoError(t, err)
			require.Zero(t, health.Counters[parkedBytes])
		})
	}
}
