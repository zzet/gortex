//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestDedicatedBaseReleaseLastConsumer(t *testing.T) {
	for _, first := range []string{"checkout", "ref"} {
		t.Run(first, func(t *testing.T) {
			ctx := t.Context()
			f := newLifecycleFixture(t)
			defer f.close()
			runtime := installStartupPublisherRuntime(t, f)
			root := f.gitRepo("release")
			registered, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
			require.NoError(t, err)
			require.NoError(t, f.lc.reconcileFamilyNow(ctx, registered.FamilyID, root))
			graphID := GraphIDFor(registered.Prefix)
			dependent := allocateDependentCheckout(t, f, registered.FamilyID, "dormant")
			_, err = f.catalog.GetOrCreateRefView(ctx, store_sqlite.RefView{
				RefViewID: "reader", GraphID: graphID, SelectorKind: "git_ref", SelectorValue: "refs/heads/main",
				EnrichmentProfile: "default", State: store_sqlite.RefViewPending, ExactView: true,
			})
			require.NoError(t, err)
			publisher := startupPublisher(t, f)
			published := publisher.PublishRepo(ctx, registered.Prefix)
			require.NoError(t, published.Err)
			require.Positive(t, published.GenerationID)
			owner := f.checkoutOf(registered.Prefix)
			if first == "checkout" {
				require.NoError(t, f.catalog.DeleteCheckout(ctx, dependent))
			} else {
				require.NoError(t, f.catalog.DeleteRefView(ctx, "reader"))
			}
			require.NoError(t, f.lc.sweepUnusedDedicatedBase(ctx))
			require.Equal(t, published.GenerationID, f.familyOf(registered.Prefix).ActiveGenerationID)
			if first == "checkout" {
				require.NoError(t, f.catalog.DeleteRefView(ctx, "reader"))
			} else {
				require.NoError(t, f.catalog.DeleteCheckout(ctx, dependent))
			}

			// A publisher between claim and adoption can have dropped its
			// observation gate without surrendering the owner.
			leave, err := runtime.admitOwner(ctx, graphID, store_sqlite.DedicatedBaseOwner{
				CheckoutID: owner.CheckoutID, Incarnation: owner.Incarnation,
			})
			require.NoError(t, err)
			err = f.lc.sweepUnusedDedicatedBase(ctx)
			leave()
			require.NoError(t, err)
			require.Equal(t, published.GenerationID, f.familyOf(registered.Prefix).ActiveGenerationID)

			gate := NewViewBuildGate()
			gate.Open()
			f.lc.SetBuildGate(gate)
			lease := f.lc.ViewLeases().Acquire(published.GenerationID)
			defer lease.Release()
			f.lc.requestDedicatedReleaseScan()
			_, pending, err := f.lc.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
			require.True(t, pending)
			require.Zero(t, f.familyOf(registered.Prefix).ActiveGenerationID)
			require.Equal(t, owner.HeadTree, f.checkoutOf(registered.Prefix).HeadTree)
			f.lc.sweepRetirements(ctx)
			requireCatalogGenerationPresent(t, f.store, published.GenerationID)
			lease.Release()
			f.lc.sweepRetirements(ctx)
			requireGenerationRetired(t, f.store, published.GenerationID)

			allocateDependentCheckout(t, f, registered.FamilyID, "returning")
			back := publisher.PublishRepo(ctx, registered.Prefix)
			require.NoError(t, back.Err)
			require.Greater(t, back.GenerationID, published.GenerationID)
			require.Equal(t, published.TreeOID, back.TreeOID)
			require.Equal(t, back.GenerationID, f.familyOf(registered.Prefix).ActiveGenerationID)
		})
	}
}

func TestDedicatedBaseReleaseRearmsOneShotRefDemand(t *testing.T) {
	f := newRefViewFixture(t)
	manager, demands := demandingManager(t, f)
	manager.demandCommittedBase(builderRepoPrefix, 0)
	manager.demandCommittedBase(builderRepoPrefix, 2)
	manager.demandCommittedBase(builderRepoPrefix, 2)
	require.Equal(t, []string{builderRepoPrefix, builderRepoPrefix}, demands.asked())
}
