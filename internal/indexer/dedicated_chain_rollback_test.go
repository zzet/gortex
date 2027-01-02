//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func (f *fanoutFixture) rollbackBase(tree, revision string, parent int64, state store_sqlite.ViewGenerationState) int64 {
	f.t.Helper()
	id, err := f.catalog.CreateViewGeneration(f.t.Context(), store_sqlite.ViewGeneration{
		GraphID: f.graphID, OwnerKind: checkoutLayerOwnerKind, CheckoutID: f.ownerID,
		GenerationKind: DedicatedBaseGenerationKind, BaseGenerationID: parent, State: state,
		TreeOID: tree, ConfigHash: "config", ExtractorVersions: "extractors", ResolverVersion: "resolver",
		DependencyRevision: revision,
	})
	require.NoError(f.t, err)
	return id
}

func (f *fanoutFixture) claimRollbackTree(tree string, active, parent int64) store_sqlite.DedicatedBaseBuildClaim {
	f.t.Helper()
	ctx := f.t.Context()
	desire, err := f.catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: f.authority, ExpectedDesiredEpoch: f.desire.Epoch,
		Identity: store_sqlite.DedicatedBaseIdentity{
			TreeOID: tree, ConfigHash: "config", ExtractorVersions: "extractors", ResolverVersion: "resolver",
			DependencyRevision: "cohort",
		},
	})
	require.NoError(f.t, err)
	f.desire = desire
	claim, err := f.catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "attempt-" + tree, ExpectedActiveGenerationID: active,
		BaseGenerationID: parent, CreatedAt: 1000 + desire.Epoch, ProvenanceCommitOID: "commit-" + tree,
	})
	require.NoError(f.t, err)
	return claim
}

func (f *fanoutFixture) publishRollbackHead(parent int64) int64 {
	f.t.Helper()
	ctx := f.t.Context()
	claim := f.claimRollbackTree("C", 0, parent)
	require.NoError(f.t, f.catalog.PublishViewGeneration(ctx, claim.GenerationID, 1002))
	adoption, err := f.catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim})
	require.NoError(f.t, err)
	return adoption.GenerationID
}

func (f *fanoutFixture) storedRollbackReasons() map[int64]StoredCopyReason {
	f.t.Helper()
	health, err := f.lifecycle.ViewsHealth(f.t.Context())
	require.NoError(f.t, err)
	reasons := map[int64]StoredCopyReason{}
	for _, repo := range health.StoredCopies {
		if repo.GraphID == f.graphID {
			for _, copy := range repo.Copies {
				reasons[copy.GenerationID] = copy.Reason
			}
		}
	}
	return reasons
}

func TestDedicatedChainRetirementDistinctRollbackTrees(t *testing.T) {
	f := newFanoutFixture(t)
	ctx := t.Context()
	ready, old := store_sqlite.ViewGenerationReady, store_sqlite.ViewGenerationSuperseded
	// Active C -> A. The two slots should buy B -> E and D, not another
	// copy of any of those four trees or a mixed-cohort composition.
	d := f.rollbackBase("D", "cohort", 0, old)
	olderB := f.rollbackBase("B", "cohort", 0, old)
	duplicateE := f.rollbackBase("E", "cohort", 0, old)
	e := f.rollbackBase("E", "cohort", 0, ready)
	b := f.rollbackBase("B", "cohort", e, old)
	a := f.rollbackBase("A", "cohort", 0, ready)
	c := f.publishRollbackHead(a)
	foreign := f.rollbackBase("X", "other", 0, ready)
	mixedB := f.rollbackBase("B", "cohort", foreign, old)
	duplicateA := f.rollbackBase("A", "cohort", 0, old)
	duplicateC := f.rollbackBase("C", "cohort", 0, old)

	route := func(name string, base int64) int64 {
		f.dependent(name, name)
		commit, err := f.catalog.CreateViewGeneration(ctx, store_sqlite.ViewGeneration{
			GraphID: f.graphID, CheckoutID: name, OwnerKind: checkoutLayerOwnerKind,
			GenerationKind: CommitLayerGenerationKind, BaseGenerationID: base, State: ready,
		})
		require.NoError(t, err)
		require.NoError(t, f.catalog.UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
			CheckoutID: name, GraphID: f.graphID, CommitGenerationID: commit, State: store_sqlite.RouteActive,
		}))
		return commit
	}
	stale, kept := route("duplicate", duplicateC), route("rollback", b)
	scan := staleBaseScan{l: f.lifecycle}
	require.True(t, scan.holds(ctx, f.graphID, stale))
	require.False(t, scan.holds(ctx, f.graphID, kept))
	require.Equal(t, map[int64]StoredCopyReason{
		a: StoredCopyActive, e: StoredCopyRetention, d: StoredCopyRetention, duplicateC: StoredCopyWorktree,
		duplicateA: StoredCopyRetired, duplicateE: StoredCopyRetired, olderB: StoredCopyRetired, foreign: StoredCopyRetired,
	}, f.storedRollbackReasons())

	require.NoError(t, f.catalog.DeleteCheckoutRoute(ctx, "duplicate"))
	f.lifecycle.sweepRetirements(ctx)
	for _, id := range []int64{olderB, duplicateE, mixedB, foreign, duplicateA, duplicateC} {
		requireGenerationRetired(t, f.store, id)
	}
	requireCatalogGenerationPresent(t, f.store, d)
	claim := f.claimRollbackTree("B", c, 0)
	require.Equal(t, "ready", claim.Status, "a revert must not allocate a new build")
	require.Equal(t, b, claim.GenerationID)
	adoption, err := f.catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim})
	require.NoError(t, err)
	require.True(t, adoption.AdoptedRestored)
	require.Equal(t, b, adoption.GenerationID)
}

func TestDedicatedChainRetirementBoundedRollbackLookup(t *testing.T) {
	f := newFanoutFixture(t)
	f.lifecycle.supersededChainRetention = 1
	f.dependent("reader", "reader")
	f.publishRollbackHead(0)
	old := store_sqlite.ViewGenerationSuperseded
	d := f.rollbackBase("D", "cohort", 0, old)
	b := f.rollbackBase("B", "cohort", 0, old)
	x := f.rollbackBase("X", "old-cohort", 0, store_sqlite.ViewGenerationReady)
	for i := range store_sqlite.DedicatedBaseReuseCandidateLimit {
		state := old
		if i == 0 {
			state = store_sqlite.ViewGenerationReady
		}
		f.rollbackBase("B", "cohort", x, state)
	}
	// The matching but unusable prefix hides B from the publisher. Keep it
	// for rediscovery, without spending the one reachable slot on it yet.
	f.lifecycle.sweepRetirements(t.Context())
	requireGenerationRetired(t, f.store, x)
	requireCatalogGenerationPresent(t, f.store, b)
	requireCatalogGenerationPresent(t, f.store, d)
	f.lifecycle.sweepRetirements(t.Context())
	requireGenerationRetired(t, f.store, d)
	requireCatalogGenerationPresent(t, f.store, b)
}

func TestDedicatedChainRetirementRollbackDepthAndIncompleteInventory(t *testing.T) {
	f := newFanoutFixture(t)
	f.lifecycle.supersededChainRetention = 1
	f.dependent("reader", "reader")
	active := f.publishRollbackHead(0)
	root := f.rollbackBase("root", "cohort", 0, store_sqlite.ViewGenerationReady)
	parent := root
	for range graphview.MaxDedicatedBaseChainDepth - 2 {
		parent = f.rollbackBase("delta", "cohort", parent, store_sqlite.ViewGenerationReady)
	}
	last := f.rollbackBase("last", "cohort", parent, store_sqlite.ViewGenerationSuperseded)
	over := f.rollbackBase("over", "cohort", last, store_sqlite.ViewGenerationSuperseded)
	rows, err := f.lifecycle.listAllViewGenerations(t.Context())
	require.NoError(t, err)
	require.Equal(t, active, rows[len(rows)-1].GenerationID)
	require.Empty(t, f.lifecycle.dedicatedChainRetirementCandidates(t.Context(), rows[:len(rows)-1]),
		"missing active evidence must defer retirement, not infer a release")
	f.lifecycle.sweepRetirements(t.Context())
	requireGenerationRetired(t, f.store, over)
	requireCatalogGenerationPresent(t, f.store, last)
	requireCatalogGenerationPresent(t, f.store, root)
}

func TestDedicatedChainRetirementPendingClaimAndOwnerFloor(t *testing.T) {
	ctx := t.Context()
	f := newFanoutFixture(t)
	f.lifecycle.supersededChainRetention = 1
	former := f.rollbackBase("A", "cohort", 0, store_sqlite.ViewGenerationReady)
	// Re-creating the binding can reuse every name, not the old payload.
	graph, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.catalog.DeleteDedicatedGraph(ctx, f.graphID))
	require.NoError(t, f.catalog.UpsertDedicatedGraph(ctx, graph))
	f.authority, err = f.catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: f.graphID, Owner: f.authority.Owner, Token: "next-authority",
	})
	require.NoError(t, err)
	f.dependent("reader", "reader")
	active := f.publishRollbackHead(0)
	old := store_sqlite.ViewGenerationSuperseded
	b := f.rollbackBase("B", "cohort", 0, old)
	mixed := f.rollbackBase("mixed", "cohort", former, old)
	pending := f.rollbackBase("pending", "cohort", 0, old)
	claim := f.claimRollbackTree("pending", active, 0)
	require.Equal(t, pending, claim.GenerationID)
	require.Equal(t, map[int64]StoredCopyReason{
		active: StoredCopyActive, pending: StoredCopyBuilding, former: StoredCopyRetired, b: StoredCopyRetention,
	}, f.storedRollbackReasons())
	f.lifecycle.sweepRetirements(ctx)
	requireGenerationRetired(t, f.store, mixed)
	requireGenerationRetired(t, f.store, former)
	requireCatalogGenerationPresent(t, f.store, b)
	_, err = f.catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim})
	require.NoError(t, err)
}

func TestDedicatedChainRetirementReleasedStatusHasNoRollbackWindow(t *testing.T) {
	f := newFanoutFixture(t)
	ctx := t.Context()
	a := f.publish(t, "A", "commit-A", 1000, 0).GenerationID
	b := f.publish(t, "B", "commit-B", 1001, a).GenerationID
	now := time.Unix(2000, 0)
	for _, want := range []store_sqlite.DedicatedBaseReleaseOutcome{store_sqlite.DedicatedBaseIdleStarted, store_sqlite.DedicatedBaseReleased} {
		candidate, found, err := f.catalog.NextUnusedDedicatedBase(ctx, "", now, staleBaseReleaseAfter)
		require.NoError(t, err)
		require.True(t, found)
		outcome, err := f.catalog.ReleaseUnusedDedicatedBase(ctx, candidate)
		require.NoError(t, err)
		require.Equal(t, want, outcome)
		now = now.Add(staleBaseReleaseAfter)
	}
	require.Equal(t, map[int64]StoredCopyReason{a: StoredCopyRetired, b: StoredCopyRetired}, f.storedRollbackReasons())
	f.lifecycle.sweepRetirements(ctx)
	requireGenerationRetired(t, f.store, a)
	requireGenerationRetired(t, f.store, b)
}
