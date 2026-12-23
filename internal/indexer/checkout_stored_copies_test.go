//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Every full copy is listed once, with the reason the retirement sweep acts on.
func TestStoredCopiesExplainEveryFullCopy(t *testing.T) {
	f := newDedicatedChainFixture(t)
	ctx := context.Background()
	ready, superseded := store_sqlite.ViewGenerationReady, store_sqlite.ViewGenerationSuperseded
	require.NoError(t, f.store.SetRepoIndexState(graph.RepoIndexState{
		RepoPrefix: dedicatedChainRepoPrefix, NodeCount: 70, EdgeCount: 30,
	}))
	route := func(checkoutID string, generation int64) {
		require.NoError(t, f.catalog.UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
			CheckoutID: checkoutID, GraphID: dedicatedChainGraphID,
			CommitGenerationID: generation, State: store_sqlite.RouteActive,
		}))
	}

	retiring := f.base(ready, 0)
	require.NoError(t, f.catalog.SetViewGenerationState(ctx, retiring, store_sqlite.ViewGenerationRetiring, ready))
	unheld := f.base(superseded, 0)
	viewed := f.base(superseded, 0)
	require.NoError(t, f.catalog.UpsertRefView(ctx, store_sqlite.RefView{
		RefViewID: "view", GraphID: dedicatedChainGraphID, SelectorKind: "branch", SelectorValue: "release",
		EnrichmentProfile: "none", ActiveGenerationID: viewed, State: store_sqlite.RefViewReady,
	}))
	held := f.base(superseded, 0)
	// The worktree stands on a delta of the copy, not on the copy itself.
	route("dormant", f.dependentLayer("dormant", f.base(ready, held)))
	windowed := f.base(superseded, 0)
	route("windowed", f.dependentLayer("windowed", windowed))
	root := f.base(ready, 0)
	head := f.base(ready, root)
	f.activate(head)
	route("current", f.dependentLayer("current", head))
	building := f.base(store_sqlite.ViewGenerationBuilding, 0)

	lifecycle := f.lifecycle(1)
	lifecycle.buildingRecoveryCutoff = 0
	health, err := lifecycle.ViewsHealth(ctx)
	require.NoError(t, err)
	var repo RepositoryStoredCopies
	for _, r := range health.StoredCopies {
		if r.GraphID == dedicatedChainGraphID {
			repo = r
		}
	}
	require.Equal(t, dedicatedChainRepoPrefix, repo.Repo)
	reasons := map[int64]StoredCopyReason{}
	holders := map[int64][]string{}
	for _, stored := range repo.Copies {
		reasons[stored.GenerationID] = stored.Reason
		for _, worktree := range stored.Worktrees {
			require.True(t, worktree.Dormant)
			holders[stored.GenerationID] = append(holders[stored.GenerationID], worktree.CheckoutID)
		}
		holders[stored.GenerationID] = append(holders[stored.GenerationID], stored.RefViews...)
	}
	require.Equal(t, map[int64]StoredCopyReason{
		building: StoredCopyBuilding, root: StoredCopyActive, windowed: StoredCopyRetention,
		held: StoredCopyWorktree, viewed: StoredCopyRefView, unheld: StoredCopyRetired, retiring: StoredCopyRetired,
	}, reasons)
	require.Equal(t, []string{"dormant"}, holders[held])
	require.Equal(t, []string{"release"}, holders[viewed])
	require.Equal(t, []string{"windowed"}, holders[windowed])
	require.Empty(t, holders[root], "holders are named only for a replaced copy")
	require.Equal(t, 5, repo.Layers, "two base deltas and three worktree layers")

	// Status and the sweep agree on what is waiting for cleanup.
	require.NoError(t, f.catalog.DeleteCheckoutRoute(ctx, "dormant"))
	lifecycle.sweepRetirements(ctx)
	requireGenerationRetired(t, f.store, unheld)
	requireGenerationRetired(t, f.store, retiring)
	requireCatalogGenerationPresent(t, f.store, viewed)
	requireCatalogGenerationPresent(t, f.store, windowed)

	// Without its graph nothing is worth keeping; the copies stay visible.
	require.NoError(t, f.catalog.DeleteCheckoutRoute(ctx, "current"))
	require.NoError(t, f.catalog.DeleteDedicatedGraph(ctx, dedicatedChainGraphID))
	health, err = lifecycle.ViewsHealth(ctx)
	require.NoError(t, err)
	orphaned := map[int64]StoredCopyReason{}
	for _, r := range health.StoredCopies {
		if r.GraphID == dedicatedChainGraphID {
			require.Empty(t, r.Repo)
			for _, stored := range r.Copies {
				orphaned[stored.GenerationID] = stored.Reason
			}
		}
	}
	require.Equal(t, StoredCopyRetired, orphaned[root])
	require.Equal(t, StoredCopyWorktree, orphaned[windowed], "a deleted graph has no window")
}

// Generation zero's share comes from the indexer's own counters, under the
// repository's graph.
func TestStoredCopiesReportTheLiveCorpus(t *testing.T) {
	f := newDedicatedChainFixture(t)
	require.NoError(t, f.store.SetRepoIndexState(graph.RepoIndexState{RepoPrefix: "plain", NodeCount: 70, EdgeCount: 30}))
	health, err := f.lifecycle(1).ViewsHealth(context.Background())
	require.NoError(t, err)
	for _, repo := range health.StoredCopies {
		if repo.Repo == "plain" {
			require.Empty(t, repo.Copies)
			require.Equal(t, &store_sqlite.BaseCorpusCost{Nodes: 70, Edges: 30,
				IndexedBytesEstimate: store_sqlite.EstimateIndexedPayloadBytes(70, 30)}, repo.LiveCorpus)
			return
		}
	}
	t.Fatalf("the live corpus is missing: %+v", health.StoredCopies)
}

// Small retirements take one info line a minute, which counts the rest; copies,
// large and slow ones always have their own.
func TestRetiredGenerationLogDoesNotFlood(t *testing.T) {
	var log retiredGenerationLog
	now := time.Now()
	small := store_sqlite.RetiredGeneration{Rows: 10,
		Generation: store_sqlite.ViewGeneration{GenerationID: 1, GraphID: "g", OwnerKind: checkoutLayerOwnerKind, GenerationKind: "dirty"}}
	info, _, _ := log.admit(small, now)
	require.True(t, info)
	for range 3 {
		info, _, _ = log.admit(small, now.Add(time.Second))
		require.False(t, info)
	}
	info, skipped, rows := log.admit(small, now.Add(retiredLogInterval))
	require.True(t, info)
	require.EqualValues(t, 3, skipped)
	require.EqualValues(t, 30, rows)

	replaced, large, slow := small, small, small
	replaced.Generation.GenerationKind = DedicatedBaseGenerationKind
	large.Rows = retiredLogRows
	slow.Worked = retiredLogWorked
	for _, retired := range []store_sqlite.RetiredGeneration{replaced, large, slow} {
		info, _, _ = log.admit(retired, now.Add(retiredLogInterval))
		require.True(t, info)
	}
}
