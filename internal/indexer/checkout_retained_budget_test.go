//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func isolateRetainedBudgetEnv(t testing.TB, ttl, maxLayers, maxBytes string) {
	t.Helper()
	t.Setenv("GORTEX_RETAINED_LAYER_TTL", ttl)
	t.Setenv("GORTEX_RETAINED_LAYERS_MAX", maxLayers)
	t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", maxBytes)
}

type retainedBudgetFixture struct {
	t        testing.TB
	store    *store_sqlite.Store
	catalog  *store_sqlite.Catalog
	leases   *graphview.LeaseManager
	familyID string
	graphID  string
	now      time.Time
}

func newRetainedBudgetFixture(t testing.TB, start time.Time) *retainedBudgetFixture {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	cat := store.Catalog()
	const familyID = "retained-budget-family"
	const graphID = "retained-budget-graph"
	unixNow := start.Unix()
	require.NoError(t, cat.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID:          familyID,
		CommonDirIdentity: "retained-budget-common",
		State:             "ready",
		CreatedAt:         unixNow,
		LastSeen:          unixNow,
	}))
	f := &retainedBudgetFixture{
		t:        t,
		store:    store,
		catalog:  cat,
		leases:   graphview.NewLeaseManager(),
		familyID: familyID,
		graphID:  graphID,
		now:      start,
	}
	f.ensureCheckout("owner-primary")
	require.NoError(t, cat.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID:         graphID,
		OwnerCheckoutID: "owner-primary",
		RepoPrefix:      "repo",
		FamilyID:        familyID,
		State:           "ready",
	}))
	return f
}

func (f *retainedBudgetFixture) ensureCheckout(checkoutID string) {
	f.t.Helper()
	require.NoError(f.t, f.catalog.UpsertCheckout(f.t.Context(), store_sqlite.Checkout{
		CheckoutID:    checkoutID,
		Incarnation:   "inc-" + checkoutID,
		FamilyID:      f.familyID,
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeAutomatic,
		EffectiveMode: store_sqlite.CheckoutModeAutomatic,
		LastSeen:      f.now.Unix(),
	}))
}

func (f *retainedBudgetFixture) setRoute(checkoutID string, commitID, dirtyID int64, state store_sqlite.RouteState) {
	f.t.Helper()
	f.ensureCheckout(checkoutID)
	require.NoError(f.t, f.catalog.UpsertCheckoutRoute(f.t.Context(), store_sqlite.CheckoutRoute{
		CheckoutID:         checkoutID,
		GraphID:            f.graphID,
		CommitGenerationID: commitID,
		DirtyGenerationID:  dirtyID,
		State:              state,
	}))
}

func (f *retainedBudgetFixture) publishLayer(
	checkoutID, kind, layerID string, baseGenID int64, label string, storageBytes int64,
) (int64, string) {
	f.t.Helper()
	f.ensureCheckout(checkoutID)
	return f.publishLayerWithRows(checkoutID, kind, layerID, baseGenID, label, storageBytes, 0)
}

func (f *retainedBudgetFixture) publishLayerWithRows(
	checkoutID, kind, layerID string, baseGenID int64, label string, storageBytes int64, count int,
) (int64, string) {
	f.t.Helper()
	ctx := f.t.Context()
	id, h, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind:        checkoutLayerOwnerKind,
		GraphID:          f.graphID,
		CheckoutID:       checkoutID,
		LayerID:          layerID,
		GenerationKind:   kind,
		BaseGenerationID: baseGenID,
		TreeOID:          "tree-" + label,
		CreatedAt:        f.now.Unix(),
	})
	require.NoError(f.t, err)
	if count > 0 {
		path := "repo/" + label + ".go"
		nodes := make([]*graph.Node, count)
		edges := make([]*graph.Edge, 0, count-1)
		for i := range nodes {
			name := fmt.Sprintf("%s_%d", label, i)
			nodes[i] = &graph.Node{ID: "repo::" + name, Name: name, Kind: graph.KindFunction, RepoPrefix: "repo", FilePath: path}
			if i > 0 {
				edges = append(edges, &graph.Edge{From: nodes[i-1].ID, To: nodes[i].ID, Kind: graph.EdgeCalls, FilePath: path})
			}
		}
		require.NoError(f.t, h.AddBatchChecked(nodes, edges))
		require.NoError(f.t, h.SetFileMetas("repo", []graph.FileMetaRow{{FilePath: path, Size: int(storageBytes), NodeCount: count}}))
	} else if storageBytes <= 0 {
		require.NoError(f.t, h.AddBatchChecked([]*graph.Node{{
			ID:         "repo::" + label,
			Name:       label,
			Kind:       graph.KindFunction,
			RepoPrefix: "repo",
			FilePath:   "repo/" + label + ".go",
		}}, nil))
	}
	require.NoError(f.t, h.Close())
	if storageBytes > 0 && count == 0 {
		require.NoError(f.t, f.catalog.UpdateViewGenerationRollup(ctx, id, 1, 1, storageBytes))
		require.NoError(f.t, f.catalog.PublishViewGeneration(ctx, id, f.now.Unix()))
	} else {
		require.NoError(f.t, f.store.PublishPayloadGeneration(ctx, id, f.now.Unix()))
	}
	row, found, err := f.catalog.GetViewGeneration(ctx, id)
	require.NoError(f.t, err)
	require.True(f.t, found)
	return id, generationRowKey(row)
}

func (f *retainedBudgetFixture) createBuildingLayer(
	checkoutID, kind, layerID string, baseGenID int64, label string,
) (int64, string) {
	f.t.Helper()
	f.ensureCheckout(checkoutID)
	ctx := f.t.Context()
	id, h, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind:        checkoutLayerOwnerKind,
		GraphID:          f.graphID,
		CheckoutID:       checkoutID,
		LayerID:          layerID,
		GenerationKind:   kind,
		BaseGenerationID: baseGenID,
		TreeOID:          "tree-" + label,
		CreatedAt:        f.now.Unix(),
	})
	require.NoError(f.t, err)
	require.NoError(f.t, h.Close())
	row, found, err := f.catalog.GetViewGeneration(ctx, id)
	require.NoError(f.t, err)
	require.True(f.t, found)
	return id, generationRowKey(row)
}

func (f *retainedBudgetFixture) newGatedLifecycle(clockFn func() time.Time) (*CheckoutLifecycle, *ViewBuildGate) {
	f.t.Helper()
	l := newGenerationRetirementLifecycle(f.store, clockFn())
	l.leases = f.leases
	l.now = clockFn
	l.coordinators = map[string]*CheckoutCoordinator{}
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	return l, gate
}

func (f *retainedBudgetFixture) newCoordinator(checkoutID string, gate *ViewBuildGate, clockFn func() time.Time) *CheckoutCoordinator {
	f.t.Helper()
	f.ensureCheckout(checkoutID)
	return &CheckoutCoordinator{
		checkoutID: checkoutID,
		store:      f.store,
		catalog:    f.catalog,
		leases:     f.leases,
		gate:       gate,
		logger:     zap.NewNop(),
		retain:     defaultRetainedCommitLayers,
		backlog:    map[int64]struct{}{},
		now:        clockFn,
	}
}

func sweepUntilSettled(t testing.TB, l *CheckoutLifecycle) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	totalRetired := 0
	for i := 0; i < 64; i++ {
		retired, pending, err := l.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		totalRetired += retired
		if !pending {
			return totalRetired
		}
	}
	t.Fatal("SweepDeferredRetirements did not converge to pending=false")
	return totalRetired
}

func requireGenerationAbsent(t testing.TB, store *store_sqlite.Store, id int64) {
	t.Helper()
	_, found, err := store.Catalog().GetViewGeneration(t.Context(), id)
	require.NoError(t, err)
	require.False(t, found, "generation %d should have been retired", id)
}

func TestRetirementInUsePrunesNonServableRetainedAndStaleRouteHints(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newRetainedBudgetFixture(t, now)
	ctx := t.Context()

	readyCommit, readyCommitKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "ready-c", 0)
	supersededCommit, supersededKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "super-c", 0)
	require.NoError(t, f.store.MarkPayloadGenerationSuperseded(ctx, supersededCommit))

	retiringCommit, retiringCommitKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "retiring-c", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringCommit))

	retiringDirty, retiringDirtyKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), readyCommit, "retiring-d", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringDirty))

	failedDirty, failedDirtyKey := f.createBuildingLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), readyCommit, "failed-d")
	require.NoError(t, f.catalog.SetViewGenerationState(ctx, failedDirty, store_sqlite.ViewGenerationFailed, store_sqlite.ViewGenerationBuilding))

	buildingDirty, buildingDirtyKey := f.createBuildingLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), readyCommit, "building-d")

	retiringBasePin, _ := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "retiring-pin", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringBasePin))

	retiringRoutedDirty, _ := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), readyCommit, "retiring-routed-d", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringRoutedDirty))

	retiringLeased, retiringLeasedKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "retiring-leased", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringLeased))

	const missingID int64 = 999999

	c := f.newCoordinator("co", nil, func() time.Time { return now })
	c.mu.Lock()
	c.retained = []retainedCommitLayer{
		{key: readyCommitKey, generationID: readyCommit},
		{key: supersededKey, generationID: supersededCommit},
		{key: retiringCommitKey, generationID: retiringCommit},
		{key: retiringLeasedKey, generationID: retiringLeased},
		{key: "missing-commit", generationID: missingID},
	}
	c.retainedDirty = []retainedDirtyLayer{
		{key: retiringDirtyKey, generationID: retiringDirty},
		{key: failedDirtyKey, generationID: failedDirty},
		{key: buildingDirtyKey, generationID: buildingDirty},
	}
	c.routedDirty = retiringRoutedDirty
	c.basePinned = retiringBasePin
	c.mu.Unlock()
	// Co-register retiringDirty in both retainedDirty and compaction.preferred.
	c.setPreferredDirtyParent(retiringDirty, "test")

	// Servable states (ready and superseded) stay in use and intact.
	require.True(t, c.retirementInUse(readyCommit))
	require.True(t, c.retirementInUse(supersededCommit))

	// Canceled context fails closed without pruning.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	require.True(t, c.retirementInUseContext(canceledCtx, retiringCommit))
	require.True(t, c.holdsRetainedOrRouted(retiringCommit), "canceled context must not prune")

	// Live lease on a retiring generation keeps it in use without pruning.
	lease := f.leases.Acquire(retiringLeased)
	require.True(t, c.retirementInUse(retiringLeased))
	require.True(t, c.holdsRetainedOrRouted(retiringLeased), "leased retiring generation must not be pruned")
	lease.Release()

	// Now every non-servable and missing generation returns false and is pruned.
	for _, id := range []int64{
		retiringCommit, retiringDirty, failedDirty, buildingDirty,
		retiringBasePin, retiringRoutedDirty, retiringLeased, missingID,
	} {
		require.False(t, c.retirementInUse(id), "non-servable generation %d must not block retirement", id)
		require.False(t, c.holdsRetainedOrRouted(id), "non-servable generation %d must be pruned", id)
	}
	require.Zero(t, c.preferredDirtyParent(), "co-held non-servable compaction.preferred must be cleared")
	c.mu.Lock()
	require.Zero(t, c.routedDirty)
	require.Zero(t, c.basePinned)
	require.Len(t, c.retained, 2, "ready and superseded commits must remain intact")
	require.Empty(t, c.retainedDirty)
	c.mu.Unlock()

	// Coordinator without store/catalog fails closed.
	unwired := &CheckoutCoordinator{
		retained: []retainedCommitLayer{{key: "k", generationID: 42}},
	}
	require.True(t, unwired.retirementInUse(42))
	require.True(t, unwired.holdsRetainedOrRouted(42))
}

func TestRetiringGenerationInRetainedCacheUnsticksAndRetiresAncestorChain(t *testing.T) {
	isolateRetainedBudgetEnv(t, "1h", "0", "0")
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return clock }
	f := newRetainedBudgetFixture(t, clock)
	ctx := t.Context()

	l, gate := f.newGatedLifecycle(nowFn)
	c := f.newCoordinator("co", gate, nowFn)
	l.coordinators["co"] = c

	activeCommit, activeCommitKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "active-c", 0)
	activeDirty, activeDirtyKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), activeCommit, "active-d", 0)
	f.setRoute("co", activeCommit, activeDirty, store_sqlite.RouteActive)

	deadParentCommit, _ := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "dead-parent-c", 0)
	retiringChildDirty, retiringChildKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), deadParentCommit, "retiring-child-d", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringChildDirty))

	retiringCommit, retiringCommitKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "retiring-solo-c", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringCommit))

	retiringBasePin, _ := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "retiring-pin-c", 0)
	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, retiringBasePin))

	c.retainCommit(ctx, activeCommitKey, activeCommit)
	c.retainDirty(ctx, activeDirtyKey, activeDirty)
	c.rememberRoutedCommit(activeCommit)
	c.rememberRoutedDirty(activeDirty)
	// Keep deadParentCommit unretained so retiringChildDirty reproduces the
	// Based-pinning cascade directly.
	c.mu.Lock()
	c.retained = append(c.retained, retainedCommitLayer{key: retiringCommitKey, generationID: retiringCommit})
	c.retainedDirty = append(c.retainedDirty, retainedDirtyLayer{key: retiringChildKey, generationID: retiringChildDirty})
	c.basePinned = retiringBasePin
	c.mu.Unlock()

	retired := sweepUntilSettled(t, l)
	require.GreaterOrEqual(t, retired, 4)

	requireGenerationAbsent(t, f.store, retiringChildDirty)
	requireGenerationAbsent(t, f.store, deadParentCommit)
	requireGenerationAbsent(t, f.store, retiringCommit)
	requireGenerationAbsent(t, f.store, retiringBasePin)
	requireCatalogGenerationPresent(t, f.store, activeCommit)
	requireCatalogGenerationPresent(t, f.store, activeDirty)
	c.mu.Lock()
	require.Zero(t, c.basePinned)
	c.mu.Unlock()

	t.Run("retiring_preferred_and_non_servable_db_route", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "10m", "0", "0")
		subClock := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
		subNow := func() time.Time { return subClock }
		sf := newRetainedBudgetFixture(t, subClock)
		sl, sgate := sf.newGatedLifecycle(subNow)
		sc := sf.newCoordinator("co-pref", sgate, subNow)
		sl.coordinators["co-pref"] = sc

		oldCommit, oldCommitKey := sf.publishLayer("co-pref", CommitLayerGenerationKind, commitLayerID("co-pref"), 0, "old-c", 0)
		oldDirty, oldDirtyKey := sf.publishLayer("co-pref", DirtyLayerGenerationKind, dirtyLayerID("co-pref"), oldCommit, "old-d", 0)
		retiringPref, _ := sf.publishLayer("co-pref", DirtyLayerGenerationKind, dirtyLayerID("co-pref"), oldDirty, "retiring-pref", 0)
		require.NoError(t, sf.catalog.BeginViewGenerationRetirement(ctx, retiringPref))

		// Also create a non-servable DB route slot (failed commit) to confirm Phase 3
		// never installs non-servable DB route slots into coordinator hints.
		failedRouteCommit, _ := sf.createBuildingLayer("co-pref", CommitLayerGenerationKind, commitLayerID("co-pref"), 0, "failed-route-c")
		require.NoError(t, sf.catalog.SetViewGenerationState(ctx, failedRouteCommit, store_sqlite.ViewGenerationFailed, store_sqlite.ViewGenerationBuilding))
		sf.setRoute("co-pref", failedRouteCommit, 0, store_sqlite.RouteActive)

		sc.retainCommit(ctx, oldCommitKey, oldCommit)
		sc.retainDirty(ctx, oldDirtyKey, oldDirty)
		// Standalone compaction.preferred (NOT in sc.retainedDirty).
		sc.setPreferredDirtyParent(retiringPref, "test")

		subClock = subClock.Add(15 * time.Minute)
		sweepUntilSettled(t, sl)

		require.Zero(t, sc.preferredDirtyParent(), "Phase 3 must clear retiring compaction.preferred")
		sc.mu.Lock()
		require.Zero(t, sc.routedCommit, "non-servable DB route slot must not be installed into routedCommit")
		require.Zero(t, sc.routedDirty)
		sc.mu.Unlock()
		requireGenerationAbsent(t, sf.store, retiringPref)
		requireGenerationAbsent(t, sf.store, oldDirty)
		requireGenerationAbsent(t, sf.store, oldCommit)
	})

	t.Run("external_route_reset_to_pending_clears_stale_servable_hints", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "10m", "0", "0")
		subClock := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
		subNow := func() time.Time { return subClock }
		sf := newRetainedBudgetFixture(t, subClock)
		sl, sgate := sf.newGatedLifecycle(subNow)
		sc := sf.newCoordinator("co-reset", sgate, subNow)
		sl.coordinators["co-reset"] = sc

		c1, c1Key := sf.publishLayer("co-reset", CommitLayerGenerationKind, commitLayerID("co-reset"), 0, "reset-c", 0)
		d1, d1Key := sf.publishLayer("co-reset", DirtyLayerGenerationKind, dirtyLayerID("co-reset"), c1, "reset-d", 0)
		sc.retainCommit(ctx, c1Key, c1)
		sc.retainDirty(ctx, d1Key, d1)
		sc.rememberRoutedCommit(c1)
		sc.rememberRoutedDirty(d1)
		// Externally reset DB route to RoutePending (0, 0).
		sf.setRoute("co-reset", 0, 0, store_sqlite.RoutePending)

		subClock = subClock.Add(15 * time.Minute)
		sweepUntilSettled(t, sl)

		sc.mu.Lock()
		require.Zero(t, sc.routedCommit)
		require.Zero(t, sc.routedDirty)
		sc.mu.Unlock()
		requireGenerationAbsent(t, sf.store, d1)
		requireGenerationAbsent(t, sf.store, c1)
	})

	t.Run("nil_owed_map_does_not_panic", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "1h", "0", "0")
		subClock := time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC)
		sf := newRetainedBudgetFixture(t, subClock)
		orphan, _ := sf.publishLayer("co-nil", DirtyLayerGenerationKind, dirtyLayerID("co-nil"), 0, "nil-owed-orphan", 0)
		sl := &CheckoutLifecycle{
			store:   sf.store,
			catalog: sf.catalog,
			leases:  sf.leases,
			logger:  zap.NewNop(),
			now:     func() time.Time { return subClock },
			// owed intentionally nil
		}
		require.NotPanics(t, func() {
			sl.oweRetirement(orphan)
			_, _, err := sl.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
		})

		// Second lifecycle with owed: nil and an undiscovered orphan so
		// SweepDeferredRetirements exercises nil-map initialization during
		// discovery directly (before any oweRetirement call).
		sfDiscover := newRetainedBudgetFixture(t, subClock)
		undiscovered, _ := sfDiscover.publishLayer("co-nil-discover", DirtyLayerGenerationKind, dirtyLayerID("co-nil-discover"), 0, "nil-owed-discovered", 0)
		sgate := NewViewBuildGate()
		sgate.Open()
		slDiscover := &CheckoutLifecycle{
			store:   sfDiscover.store,
			catalog: sfDiscover.catalog,
			leases:  sfDiscover.leases,
			logger:  zap.NewNop(),
			now:     func() time.Time { return subClock },
			// owed intentionally nil
		}
		slDiscover.SetBuildGate(sgate)
		require.NotPanics(t, func() {
			retired := sweepUntilSettled(t, slDiscover)
			require.Equal(t, 1, retired)
		})
		slDiscover.coordMu.Lock()
		require.NotNil(t, slDiscover.owed, "discovery must initialize nil owed map")
		slDiscover.coordMu.Unlock()
		requireGenerationAbsent(t, sfDiscover.store, undiscovered)
	})
}

func TestEnsureRouteClearsRoutedDirtySoResetLayerRetires(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newRetainedBudgetFixture(t, now)
	ctx := t.Context()

	c := f.newCoordinator("co-ensure", nil, func() time.Time { return now })

	// Arm 1: !found creates a RoutePending row and clears routedCommit/routedDirty.
	c.rememberRoutedCommit(111)
	c.rememberRoutedDirty(222)
	route, err := c.ensureRoute(ctx, primaryBase{graphID: f.graphID})
	require.NoError(t, err)
	require.Equal(t, store_sqlite.RoutePending, route.State)
	c.mu.Lock()
	require.Zero(t, c.routedCommit)
	require.Zero(t, c.routedDirty)
	c.mu.Unlock()

	// Arm 2: same-graph route externally reset to RoutePending (0, 0) clears stale hints.
	c1, _ := f.publishLayer("co-ensure", CommitLayerGenerationKind, commitLayerID("co-ensure"), 0, "ensure-c1", 0)
	d1, _ := f.publishLayer("co-ensure", DirtyLayerGenerationKind, dirtyLayerID("co-ensure"), c1, "ensure-d1", 0)
	c.rememberRoutedCommit(c1)
	c.rememberRoutedDirty(d1)
	f.setRoute("co-ensure", 0, 0, store_sqlite.RoutePending)
	route, err = c.ensureRoute(ctx, primaryBase{graphID: f.graphID})
	require.NoError(t, err)
	require.Zero(t, route.CommitGenerationID)
	require.Zero(t, route.DirtyGenerationID)
	c.mu.Lock()
	require.Zero(t, c.routedCommit)
	require.Zero(t, c.routedDirty)
	c.mu.Unlock()

	// Arm 3: graph-change reset clears routedCommit/routedDirty before retiring
	// previous generations; even if previousDirty is fenced to retiring and lands
	// on c.backlog, c.retirementInUse does not block it and SweepRetirements collects it.
	const graph2 = "retained-budget-graph-2"
	f.ensureCheckout("owner-primary-2")
	require.NoError(t, f.catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID:         graph2,
		OwnerCheckoutID: "owner-primary-2",
		RepoPrefix:      "repo2",
		FamilyID:        f.familyID,
		State:           "ready",
	}))
	c2, c2Key := f.publishLayer("co-ensure", CommitLayerGenerationKind, commitLayerID("co-ensure"), 0, "ensure-c2", 0)
	d2, d2Key := f.publishLayer("co-ensure", DirtyLayerGenerationKind, dirtyLayerID("co-ensure"), c2, "ensure-d2", 0)
	f.setRoute("co-ensure", c2, d2, store_sqlite.RouteActive)
	c.retainCommit(ctx, c2Key, c2)
	c.retainDirty(ctx, d2Key, d2)
	c.rememberRoutedCommit(c2)
	c.rememberRoutedDirty(d2)

	// Lease d2 briefly during ensureRoute so offerRetire queues d2 on c.backlog
	// (simulating WAL-yield/refusal during reset), then fence to retiring and release.
	lease := f.leases.Acquire(d2)
	route, err = c.ensureRoute(ctx, primaryBase{graphID: graph2})
	require.NoError(t, err)
	require.Equal(t, graph2, route.GraphID)
	c.mu.Lock()
	require.Zero(t, c.routedCommit)
	require.Zero(t, c.routedDirty)
	c.mu.Unlock()
	lease.Release()

	require.NoError(t, f.catalog.BeginViewGenerationRetirement(ctx, d2))
	c.deferRetire(d2, "simulated yield during ensureRoute")
	require.False(t, c.retirementInUse(d2), "cleared routedDirty must not block retiring d2")
	require.GreaterOrEqual(t, c.SweepRetirements(ctx), 1)
	requireGenerationAbsent(t, f.store, d2)
	requireGenerationAbsent(t, f.store, c2)
}

func TestIdleDaemonWithRetainedLayersDoesNotSpinOrAdmitBuildLane(t *testing.T) {
	isolateRetainedBudgetEnv(t, "1h", "8", "0")
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return clock }
	f := newRetainedBudgetFixture(t, clock)
	ctx := t.Context()

	l, gate := f.newGatedLifecycle(nowFn)
	c := f.newCoordinator("co-idle", gate, nowFn)
	l.coordinators["co-idle"] = c

	cRouted, cRoutedKey := f.publishLayer("co-idle", CommitLayerGenerationKind, commitLayerID("co-idle"), 0, "idle-c-routed", 0)
	dRouted, dRoutedKey := f.publishLayer("co-idle", DirtyLayerGenerationKind, dirtyLayerID("co-idle"), cRouted, "idle-d-routed", 0)
	cRetained, cRetainedKey := f.publishLayer("co-idle", CommitLayerGenerationKind, commitLayerID("co-idle"), 0, "idle-c-ret", 0)
	dRetained, dRetainedKey := f.publishLayer("co-idle", DirtyLayerGenerationKind, dirtyLayerID("co-idle"), cRetained, "idle-d-ret", 0)

	f.setRoute("co-idle", cRouted, dRouted, store_sqlite.RouteActive)
	c.retainCommit(ctx, cRetainedKey, cRetained)
	c.retainDirty(ctx, dRetainedKey, dRetained)
	c.retainCommit(ctx, cRoutedKey, cRouted)
	c.retainDirty(ctx, dRoutedKey, dRouted)
	c.rememberRoutedCommit(cRouted)
	c.rememberRoutedDirty(dRouted)

	beforeAdmitted := gate.Stats().AdmittedBackground
	beforeMetrics := viewmetrics.Read()
	bgAdmittedKey := viewmetrics.ViewBuildAdmissionTotal + "{priority=" + viewmetrics.BuildPriorityBackground + ",outcome=" + viewmetrics.BuildAdmissionAdmitted + "}"
	refusedLeasedKey := viewmetrics.GenerationRetireRefusedTotal + "{reason=" + viewmetrics.RefusedLeased + "}"

	for i := 0; i < 5; i++ {
		clock = clock.Add(30 * time.Second)
		retired, pending, err := l.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		require.Zero(t, retired)
		require.False(t, pending, "idle retained layers must not keep pending=true")
	}

	afterMetrics := viewmetrics.Read()
	l.coordMu.Lock()
	require.Empty(t, l.owed)
	l.coordMu.Unlock()
	require.Zero(t, l.deferredRetirementEligibleSince.Load())
	require.Zero(t, gate.Stats().AdmittedBackground-beforeAdmitted)
	require.Zero(t, counterDeltaKey(beforeMetrics, afterMetrics, bgAdmittedKey))
	require.Zero(t, counterDeltaKey(beforeMetrics, afterMetrics, refusedLeasedKey))

	for _, id := range []int64{cRouted, dRouted, cRetained, dRetained} {
		row, found, err := f.catalog.GetViewGeneration(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, store_sqlite.ViewGenerationReady, row.State)
	}

	t.Run("contention_and_throttle", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "10m", "8", "0")
		subClock := time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC)
		subNow := func() time.Time { return subClock }
		sf := newRetainedBudgetFixture(t, subClock)
		sl, sgate := sf.newGatedLifecycle(subNow)
		sc := sf.newCoordinator("co-ct", sgate, subNow)
		sl.coordinators["co-ct"] = sc

		cKeep, cKeepKey := sf.publishLayer("co-ct", CommitLayerGenerationKind, commitLayerID("co-ct"), 0, "ct-keep", 0)
		cExp, cExpKey := sf.publishLayer("co-ct", CommitLayerGenerationKind, commitLayerID("co-ct"), 0, "ct-exp", 0)
		cExtra1, cExtra1Key := sf.publishLayer("co-ct", CommitLayerGenerationKind, commitLayerID("co-ct"), 0, "ct-extra1", 0)
		cExtra2, cExtra2Key := sf.publishLayer("co-ct", CommitLayerGenerationKind, commitLayerID("co-ct"), 0, "ct-extra2", 0)

		sf.setRoute("co-ct", cKeep, 0, store_sqlite.RouteActive)
		sc.retainCommit(ctx, cExpKey, cExp)
		subClock = subClock.Add(11 * time.Minute)
		sc.retainCommit(ctx, cExtra1Key, cExtra1)
		subClock = subClock.Add(time.Second)
		sc.retainCommit(ctx, cExtra2Key, cExtra2)
		sc.retainCommit(ctx, cKeepKey, cKeep)
		sc.rememberRoutedCommit(cKeep)

		// (a) With debtKnown == false and interactiveDemand == true, eviction skips
		// without advancing lastSweep.
		sl.interactiveDemand = func() bool { return true }
		_, _, err := sl.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		sl.retainedSweep.mu.Lock()
		require.True(t, sl.retainedSweep.lastSweep.IsZero(), "busy contention must not advance lastSweep")
		sl.retainedSweep.mu.Unlock()
		require.True(t, sc.holdsRetainedOrRouted(cExp), "expired layer must not be evicted while busy")

		// (b) Clear interactiveDemand while keeping a recent lastForeground (busy == ""):
		// eviction runs immediately (no 20s edit_idle starvation) and does NOT self-bump
		// retainedLayerMutationSeq.
		sl.interactiveDemand = nil
		sc.noteForegroundCycle(time.Now())
		_, _, err = sl.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		sl.retainedSweep.mu.Lock()
		firstSweepAt := sl.retainedSweep.lastSweep
		recordedSeq := sl.retainedSweep.lastMutationSeq
		sl.retainedSweep.mu.Unlock()
		require.False(t, firstSweepAt.IsZero(), "eviction must run despite recent lastForeground")
		require.False(t, sc.holdsRetainedOrRouted(cExp), "expired layer must be evicted")
		require.Equal(t, recordedSeq, retainedLayerMutationSeq.Load(), "self-eviction must not bump retainedLayerMutationSeq")

		// (c) Reset foreground/debt state so edit_idle stand-down cannot interfere;
		// immediate second call is throttled (ran == false), and tightening
		// GORTEX_RETAINED_LAYERS_MAX bypasses the 15s throttle immediately.
		sc.compaction.mu.Lock()
		sc.compaction.lastForeground = time.Time{}
		sc.compaction.mu.Unlock()
		sl.coordMu.Lock()
		sl.owed = map[int64]struct{}{}
		sl.coordMu.Unlock()
		sl.deferredRetirementEligibleSince.Store(0)

		coords := sl.registeredCoordinators()
		require.False(t, sl.evictRetainedCoordinatorLayers(ctx, coords), "immediate second call must be throttled")
		sl.retainedSweep.mu.Lock()
		require.Equal(t, firstSweepAt, sl.retainedSweep.lastSweep)
		sl.retainedSweep.mu.Unlock()

		t.Setenv("GORTEX_RETAINED_LAYERS_MAX", "1")
		require.True(t, sl.evictRetainedCoordinatorLayers(ctx, coords), "budget env change must bypass 15s throttle")
		require.False(t, sc.holdsRetainedOrRouted(cExtra1), "older unrouted layer must be evicted to meet max=1")
		require.True(t, sc.holdsRetainedOrRouted(cExtra2), "newer unrouted layer must remain under max=1")
	})

	t.Run("shared_commit_routed_by_other_checkout", func(t *testing.T) {
		// Case 1: Checkout A keeps expired C1 in A.retained while B actively routes C1.
		t.Run("retained_in_builder", func(t *testing.T) {
			isolateRetainedBudgetEnv(t, "10m", "8", "0")
			subClock := time.Date(2026, 6, 1, 17, 0, 0, 0, time.UTC)
			subNow := func() time.Time { return subClock }
			sf := newRetainedBudgetFixture(t, subClock)
			sl, sgate := sf.newGatedLifecycle(subNow)
			coA := sf.newCoordinator("A", sgate, subNow)
			coB := sf.newCoordinator("B", sgate, subNow)
			sl.coordinators["A"] = coA
			sl.coordinators["B"] = coB

			c1, c1Key := sf.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "shared-c1", 0)
			c2, c2Key := sf.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "shared-c2", 0)
			sf.setRoute("A", c2, 0, store_sqlite.RouteActive)
			sf.setRoute("B", c1, 0, store_sqlite.RouteActive)

			coA.retainCommit(ctx, c1Key, c1)
			coA.retainCommit(ctx, c2Key, c2)
			coA.rememberRoutedCommit(c2)
			coB.rememberRoutedCommit(c1)

			subClock = subClock.Add(20 * time.Minute)
			beforeAdm := sgate.Stats().AdmittedBackground
			for i := 0; i < 3; i++ {
				retired, pending, err := sl.SweepDeferredRetirements(ctx)
				require.NoError(t, err)
				require.Zero(t, retired)
				require.False(t, pending)
				subClock = subClock.Add(30 * time.Second)
			}
			require.True(t, coA.holdsRetainedOrRouted(c1), "C1 must not be evicted from A.retained while routed by B")
			sl.coordMu.Lock()
			require.Empty(t, sl.owed)
			sl.coordMu.Unlock()
			require.Zero(t, sl.retirementParkedCount())
			require.Zero(t, sgate.Stats().AdmittedBackground-beforeAdm)
		})

		// Case 2: Cold restart where A.retained == nil and B.routedCommit == 0 while B routes C1 in DB.
		t.Run("cold_restart_syncs_route_hint", func(t *testing.T) {
			isolateRetainedBudgetEnv(t, "10m", "8", "0")
			subClock := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)
			subNow := func() time.Time { return subClock }
			sf := newRetainedBudgetFixture(t, subClock)
			sl, sgate := sf.newGatedLifecycle(subNow)
			coA := sf.newCoordinator("A", sgate, subNow)
			coB := sf.newCoordinator("B", sgate, subNow)
			sl.coordinators["A"] = coA
			sl.coordinators["B"] = coB

			c1, _ := sf.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "cold-c1", 0)
			c2, _ := sf.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "cold-c2", 0)
			sf.setRoute("A", c2, 0, store_sqlite.RouteActive)
			sf.setRoute("B", c1, 0, store_sqlite.RouteActive)

			// First sweep discovers C1 (builder A no longer routes it), hits
			// GenerationReferencedError{Routed: true}, syncs coB.routedCommit = C1
			// via anyRegisteredCoordinatorRoutesInCatalog, and drops C1 without parking.
			retired, pending, err := sl.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
			require.Zero(t, retired)
			require.False(t, pending)
			require.Zero(t, sl.retirementParkedCount())
			coB.mu.Lock()
			require.Equal(t, c1, coB.routedCommit)
			coB.mu.Unlock()

			// Subsequent sweeps admit 0 background build-lane passes.
			beforeAdm := sgate.Stats().AdmittedBackground
			for i := 0; i < 3; i++ {
				subClock = subClock.Add(30 * time.Second)
				retired, pending, err = sl.SweepDeferredRetirements(ctx)
				require.NoError(t, err)
				require.Zero(t, retired)
				require.False(t, pending)
			}
			require.Zero(t, sgate.Stats().AdmittedBackground-beforeAdm)
			requireCatalogGenerationPresent(t, sf.store, c1)
		})
	})
}

func TestPublishThenRetainRaceDropsFalsePositiveOwedDebt(t *testing.T) {
	isolateRetainedBudgetEnv(t, "1h", "8", "0")
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return clock }
	f := newRetainedBudgetFixture(t, clock)
	ctx := t.Context()

	l, gate := f.newGatedLifecycle(nowFn)
	c1 := f.newCoordinator("co1", gate, nowFn)
	c2 := f.newCoordinator("co2", gate, nowFn)
	c3 := f.newCoordinator("co3", gate, nowFn)
	l.coordinators["co1"] = c1
	l.coordinators["co2"] = c2
	l.coordinators["co3"] = c3

	commitID, commitKey := f.publishLayer("co1", CommitLayerGenerationKind, commitLayerID("co1"), 0, "race-c", 0)
	routedDirty, routedDirtyKey := f.publishLayer("co1", DirtyLayerGenerationKind, dirtyLayerID("co1"), commitID, "race-routed-d", 0)
	justPublished, justPublishedKey := f.publishLayer("co1", DirtyLayerGenerationKind, dirtyLayerID("co1"), commitID, "race-just-pub", 0)
	sharedCommitID, sharedCommitKey := f.publishLayer("co1", CommitLayerGenerationKind, commitLayerID("co1"), 0, "race-shared-c", 0)

	f.setRoute("co1", commitID, routedDirty, store_sqlite.RouteActive)
	c1.retainCommit(ctx, commitKey, commitID)
	c1.retainDirty(ctx, routedDirtyKey, routedDirty)
	c1.rememberRoutedCommit(commitID)
	c1.rememberRoutedDirty(routedDirty)

	// Hold sharedCommit in c3.retained while putting it in c1.backlog and c2.backlog.
	c3.retainCommit(ctx, sharedCommitKey, sharedCommitID)
	c1.deferRetire(sharedCommitID, "shared commit evicted on co1")
	c2.deferRetire(sharedCommitID, "shared commit evicted on co2")

	// Simulate publish-then-retain race: hold interactive build permit while
	// SweepDeferredRetirements discovers justPublished before c1 retains it.
	permit, err := gate.Acquire(ctx, ViewBuildInteractive)
	require.NoError(t, err)
	var once sync.Once
	release := func() { once.Do(permit) }
	defer release()

	// Also seed a stale retirementReleasedAged entry for justPublished and add
	// routed+retained routedDirty directly to l.owed (routed+retained race).
	l.coordMu.Lock()
	l.owed[routedDirty] = struct{}{}
	l.retirementReleasedAged = map[int64]int64{
		justPublished: time.Now().Add(-5 * time.Minute).UnixNano(),
		routedDirty:   time.Now().Add(-5 * time.Minute).UnixNano(),
	}
	l.coordMu.Unlock()

	done := make(chan struct {
		pending bool
		err     error
	}, 1)
	go func() {
		_, pending, sweepErr := l.SweepDeferredRetirements(ctx)
		done <- struct {
			pending bool
			err     error
		}{pending: pending, err: sweepErr}
	}()

	require.Eventually(t, func() bool { return gate.Stats().BackgroundQueued == 1 }, 5*time.Second, time.Millisecond)
	// Publish completes and retains justPublished before releasing the build lane.
	c1.retainDirty(ctx, justPublishedKey, justPublished)
	release()

	res := <-done
	require.NoError(t, res.err)
	require.False(t, res.pending, "coordinator-owned false-positive debt must drain to pending=false")

	l.coordMu.Lock()
	require.Empty(t, l.owed)
	require.NotContains(t, l.retirementReleasedAged, justPublished)
	require.NotContains(t, l.retirementReleasedAged, routedDirty)
	l.coordMu.Unlock()
	require.Zero(t, l.retirementParkedCount())
	require.Empty(t, c1.pendingRetirementGenerations())
	require.Empty(t, c2.pendingRetirementGenerations())

	// Follow-up sweep returns pending=false with 0 build-lane admissions.
	beforeAdm := gate.Stats().AdmittedBackground
	retired, pending, err := l.SweepDeferredRetirements(ctx)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.False(t, pending)
	require.Zero(t, gate.Stats().AdmittedBackground-beforeAdm)

	requireCatalogGenerationPresent(t, f.store, justPublished)
	requireCatalogGenerationPresent(t, f.store, routedDirty)
	requireCatalogGenerationPresent(t, f.store, sharedCommitID)
}

func TestCommitEvictionCascadesRetainedDirtyEntries(t *testing.T) {
	isolateRetainedBudgetEnv(t, "1h", "0", "0")

	t.Run("full_reconcile_cascade", func(t *testing.T) {
		for _, retainCap := range []int{2, 1} {
			t.Run(fmt.Sprintf("retain_%d", retainCap), func(t *testing.T) {
				f := newCoordinatorFixture(t)
				c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Retain: retainCap})
				ctx := t.Context()

				// Commit 1 + Dirty 1.
				first := coordinatorReconcile(t, c)
				require.NotZero(t, first.CommitGenerationID)
				editWorktreeFile(t, f.worktree, "island.go", editedIsland)
				dirtyCycle := coordinatorReconcile(t, c)
				require.True(t, dirtyCycle.DirtyBuilt)
				c1 := dirtyCycle.CommitGenerationID
				d1 := dirtyCycle.DirtyGenerationID

				beforeMetrics := viewmetrics.Read()
				refusedBasedKey := viewmetrics.GenerationRetireRefusedTotal + "{reason=" + viewmetrics.RefusedBased + "}"

				// Commit 2.
				builderGit(t, f.worktree, "add", "-A")
				builderGit(t, f.worktree, "commit", "-m", "c2")
				second := coordinatorReconcile(t, c)
				require.True(t, second.CommitBuilt)
				require.NotEqual(t, c1, second.CommitGenerationID)

				if retainCap == 2 {
					// Commit 3 evicts C1.
					editWorktreeFile(t, f.worktree, "island.go", editedIsland+"\n// c3\n")
					builderGit(t, f.worktree, "add", "-A")
					builderGit(t, f.worktree, "commit", "-m", "c3")
					third := coordinatorReconcile(t, c)
					require.True(t, third.CommitBuilt)
				}

				afterMetrics := viewmetrics.Read()
				require.Zero(t, counterDeltaKey(beforeMetrics, afterMetrics, refusedBasedKey),
					"commit eviction cascade must not hit foreground RefusedBased")

				c.mu.Lock()
				for _, entry := range c.retainedDirty {
					require.NotEqual(t, d1, entry.generationID, "D1 must be cascaded out of retainedDirty when C1 leaves retained")
				}
				_, d1Queued := c.backlog[d1]
				_, c1Queued := c.backlog[c1]
				c.mu.Unlock()
				require.True(t, d1Queued, "D1 must be deferred on backlog")
				require.True(t, c1Queued, "C1 must be deferred on backlog")

				collected := c.SweepRetirements(ctx)
				require.GreaterOrEqual(t, collected, 2)
				requireGenerationAbsent(t, f.store, d1)
				requireGenerationAbsent(t, f.store, c1)
			})
		}
	})

	t.Run("multi_dirty_and_edge_cases", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		f := newRetainedBudgetFixture(t, now)
		ctx := t.Context()

		// (a) Multi-dirty cascade: D1a and D1b over C1 both cascade when C1 evicts.
		c := f.newCoordinator("co-multi", nil, func() time.Time { return now })
		c.retain = 2
		c1, c1Key := f.publishLayer("co-multi", CommitLayerGenerationKind, commitLayerID("co-multi"), 0, "m-c1", 0)
		d1a, d1aKey := f.publishLayer("co-multi", DirtyLayerGenerationKind, dirtyLayerID("co-multi"), c1, "m-d1a", 0)
		d1b, d1bKey := f.publishLayer("co-multi", DirtyLayerGenerationKind, dirtyLayerID("co-multi"), c1, "m-d1b", 0)
		c2, c2Key := f.publishLayer("co-multi", CommitLayerGenerationKind, commitLayerID("co-multi"), 0, "m-c2", 0)
		c3, c3Key := f.publishLayer("co-multi", CommitLayerGenerationKind, commitLayerID("co-multi"), 0, "m-c3", 0)

		c.retainCommit(ctx, c1Key, c1)
		c.retainDirty(ctx, d1aKey, d1a)
		c.retainDirty(ctx, d1bKey, d1b)
		c.retainCommit(ctx, c2Key, c2)
		c.retainCommit(ctx, c3Key, c3)

		c.mu.Lock()
		require.Empty(t, c.retainedDirty, "both D1a and D1b must cascade")
		require.Contains(t, c.backlog, d1a)
		require.Contains(t, c.backlog, d1b)
		require.Contains(t, c.backlog, c1)
		c.mu.Unlock()
		require.GreaterOrEqual(t, c.SweepRetirements(ctx), 3)
		requireGenerationAbsent(t, f.store, d1a)
		requireGenerationAbsent(t, f.store, d1b)
		requireGenerationAbsent(t, f.store, c1)

		// (b) Same-key commit displacement cleans retainedMeta, skips routedCommit
		// under c.mu, and cascades unrouted dirty children.
		cDisp := f.newCoordinator("co-disp", nil, func() time.Time { return now })
		cd1, cdKey := f.publishLayer("co-disp", CommitLayerGenerationKind, commitLayerID("co-disp"), 0, "disp-c1", 0)
		cd2, _ := f.publishLayer("co-disp", CommitLayerGenerationKind, commitLayerID("co-disp"), 0, "disp-c2", 0)
		dd1, dd1Key := f.publishLayer("co-disp", DirtyLayerGenerationKind, dirtyLayerID("co-disp"), cd1, "disp-d1", 0)

		cDisp.retainCommit(ctx, cdKey, cd1)
		cDisp.retainDirty(ctx, dd1Key, dd1)
		// First while cd1 is routedCommit: displacement removes metadata but does NOT
		// defer cd1 or cascade dd1.
		cDisp.rememberRoutedCommit(cd1)
		cDisp.retainCommit(ctx, cdKey, cd2)
		cDisp.mu.Lock()
		_, hasMeta := cDisp.retainedMeta[cd1]
		require.False(t, hasMeta, "same-key displacement must delete retainedMeta for displaced commit")
		require.NotContains(t, cDisp.backlog, cd1, "routedCommit must be skipped on same-key displacement")
		require.Len(t, cDisp.retainedDirty, 1, "dirty children of routedCommit must not cascade yet")
		cDisp.mu.Unlock()

		// Now displace when NOT routedCommit: defers old commit and cascades dirty child.
		cd3, _ := f.publishLayer("co-disp", CommitLayerGenerationKind, commitLayerID("co-disp"), 0, "disp-c3", 0)
		cDisp.rememberRoutedCommit(0)
		cDisp.retainCommit(ctx, cdKey, cd1)
		cDisp.retainCommit(ctx, cdKey, cd3)
		cDisp.mu.Lock()
		require.Contains(t, cDisp.backlog, cd1)
		require.Contains(t, cDisp.backlog, dd1)
		require.Empty(t, cDisp.retainedDirty)
		cDisp.mu.Unlock()

		// (c) c.retain == 1 tail eviction skips c.routedCommit in retainCommit,
		// then releaseCommit cascades unrouted dirty children cleanly.
		cOne := f.newCoordinator("co-one", nil, func() time.Time { return now })
		cOne.retain = 1
		co1, co1Key := f.publishLayer("co-one", CommitLayerGenerationKind, commitLayerID("co-one"), 0, "one-c1", 0)
		do1, do1Key := f.publishLayer("co-one", DirtyLayerGenerationKind, dirtyLayerID("co-one"), co1, "one-d1", 0)
		co2, co2Key := f.publishLayer("co-one", CommitLayerGenerationKind, commitLayerID("co-one"), 0, "one-c2", 0)

		cOne.retainCommit(ctx, co1Key, co1)
		cOne.retainDirty(ctx, do1Key, do1)
		cOne.rememberRoutedCommit(co1)
		cOne.retainCommit(ctx, co2Key, co2)
		cOne.mu.Lock()
		require.NotContains(t, cOne.backlog, co1, "retain==1 must skip still-routed commit in retainCommit")
		require.Len(t, cOne.retainedDirty, 1)
		cOne.mu.Unlock()

		cOne.rememberRoutedCommit(co2)
		cOne.releaseCommit(ctx, co1)
		cOne.mu.Lock()
		require.Empty(t, cOne.retainedDirty, "releaseCommit must cascade unrouted dirty children")
		require.Contains(t, cOne.backlog, do1)
		require.Contains(t, cOne.backlog, co1)
		cOne.mu.Unlock()

		// (d) preferred dirty chain D2 -> D1 -> C1 prevents retainCommit from
		// cascading D1 and defers C1 instead of inline offerRetire.
		cPref := f.newCoordinator("co-pref-chain", nil, func() time.Time { return now })
		cPref.retain = 2
		cp1, cp1Key := f.publishLayer("co-pref-chain", CommitLayerGenerationKind, commitLayerID("co-pref-chain"), 0, "pref-c1", 0)
		dp1, dp1Key := f.publishLayer("co-pref-chain", DirtyLayerGenerationKind, dirtyLayerID("co-pref-chain"), cp1, "pref-d1", 0)
		dp2, _ := f.publishLayer("co-pref-chain", DirtyLayerGenerationKind, dirtyLayerID("co-pref-chain"), dp1, "pref-d2", 0)
		dp2Key := generationIdentityKey(GenerationIdentity{
			OwnerKind:      checkoutLayerOwnerKind,
			GraphID:        f.graphID,
			LayerID:        dirtyLayerID("co-pref-chain"),
			CheckoutID:     "co-pref-chain",
			GenerationKind: DirtyLayerGenerationKind,
			// Logical dirty key stamps root commit cp1 in field 5.
			BaseGenerationID: cp1,
			TreeOID:          "tree-pref-d2",
		})
		cp2, cp2Key := f.publishLayer("co-pref-chain", CommitLayerGenerationKind, commitLayerID("co-pref-chain"), 0, "pref-c2", 0)
		cp3, cp3Key := f.publishLayer("co-pref-chain", CommitLayerGenerationKind, commitLayerID("co-pref-chain"), 0, "pref-c3", 0)

		inlineRetired := false
		cPref.retireCalled = func(int64) { inlineRetired = true }
		cPref.retainCommit(ctx, cp1Key, cp1)
		cPref.retainDirty(ctx, dp1Key, dp1)
		cPref.retainDirty(ctx, dp2Key, dp2)
		cPref.setPreferredDirtyParent(dp2, "test")

		cPref.retainCommit(ctx, cp2Key, cp2)
		cPref.retainCommit(ctx, cp3Key, cp3)
		require.False(t, inlineRetired, "commit with kept dirty children must use deferRetire, not inline offerRetire")
		cPref.mu.Lock()
		require.Len(t, cPref.retainedDirty, 2, "both preferred D2 and its chain ancestor D1 must stay in retainedDirty")
		require.Contains(t, cPref.backlog, cp1)
		cPref.mu.Unlock()
	})
}

func TestRetainedLayerTTLExpiresUnroutedLayersAndPreservesRoutedAndPreferred(t *testing.T) {
	isolateRetainedBudgetEnv(t, "10m", "0", "0")
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return clock }
	f := newRetainedBudgetFixture(t, clock)
	ctx := t.Context()

	l, gate := f.newGatedLifecycle(nowFn)
	c := f.newCoordinator("co-ttl", gate, nowFn)
	l.coordinators["co-ttl"] = c

	cRouted, cRoutedKey := f.publishLayer("co-ttl", CommitLayerGenerationKind, commitLayerID("co-ttl"), 0, "ttl-c-routed", 0)
	dRouted, dRoutedKey := f.publishLayer("co-ttl", DirtyLayerGenerationKind, dirtyLayerID("co-ttl"), cRouted, "ttl-d-routed", 0)
	dPref, dPrefKey := f.publishLayer("co-ttl", DirtyLayerGenerationKind, dirtyLayerID("co-ttl"), cRouted, "ttl-d-pref", 0)
	cOld, cOldKey := f.publishLayer("co-ttl", CommitLayerGenerationKind, commitLayerID("co-ttl"), 0, "ttl-c-old", 0)
	dOld, dOldKey := f.publishLayer("co-ttl", DirtyLayerGenerationKind, dirtyLayerID("co-ttl"), cOld, "ttl-d-old", 0)

	f.setRoute("co-ttl", cRouted, dRouted, store_sqlite.RouteActive)
	c.retainCommit(ctx, cOldKey, cOld)
	c.retainDirty(ctx, dOldKey, dOld)
	c.retainCommit(ctx, cRoutedKey, cRouted)
	c.retainDirty(ctx, dPrefKey, dPref)
	c.retainDirty(ctx, dRoutedKey, dRouted)
	c.rememberRoutedCommit(cRouted)
	c.rememberRoutedDirty(dRouted)
	c.setPreferredDirtyParent(dPref, "test")

	// At +9m: nothing evicted.
	clock = clock.Add(9 * time.Minute)
	retired, pending, err := l.SweepDeferredRetirements(ctx)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.False(t, pending)
	requireCatalogGenerationPresent(t, f.store, cOld)
	requireCatalogGenerationPresent(t, f.store, dOld)

	// At +11m (total 11m): D_old and C_old evict leaf-first and retire cleanly,
	// while C_routed, D_routed, and D_pref remain Ready and intact.
	clock = clock.Add(2 * time.Minute)
	retired = sweepUntilSettled(t, l)
	require.Equal(t, 2, retired)
	requireGenerationAbsent(t, f.store, dOld)
	requireGenerationAbsent(t, f.store, cOld)
	for _, id := range []int64{cRouted, dRouted, dPref} {
		row, found, err := f.catalog.GetViewGeneration(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, store_sqlite.ViewGenerationReady, row.State)
	}

	// Verify releaseCommit/releaseDirty refresh lastUsedAt so a layer routed for 2h
	// gets a full 10m TTL after becoming unrouted.
	clock = clock.Add(2 * time.Hour)
	cNew, cNewKey := f.publishLayer("co-ttl", CommitLayerGenerationKind, commitLayerID("co-ttl"), 0, "ttl-c-new", 0)
	dNew, dNewKey := f.publishLayer("co-ttl", DirtyLayerGenerationKind, dirtyLayerID("co-ttl"), cNew, "ttl-d-new", 0)
	f.setRoute("co-ttl", cNew, dNew, store_sqlite.RouteActive)
	c.rememberRoutedCommit(cNew)
	c.rememberRoutedDirty(dNew)
	c.retainCommit(ctx, cNewKey, cNew)
	c.retainDirty(ctx, dNewKey, dNew)
	c.releaseCommit(ctx, cRouted)
	c.releaseDirty(ctx, dRouted)

	// +9m after release: cRouted and dRouted must still be alive.
	clock = clock.Add(9 * time.Minute)
	retired, pending, err = l.SweepDeferredRetirements(ctx)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.False(t, pending)
	requireCatalogGenerationPresent(t, f.store, cRouted)
	requireCatalogGenerationPresent(t, f.store, dRouted)

	// Backward clock rewind still allows throttle to run.
	rewindTime := clock.Add(-time.Minute)
	clock = rewindTime
	require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()),
		"backward clock rewind must allow throttle to run")
}

func TestGlobalRetainedLayerCountAndByteBudgetsEvictOldestAcrossCoordinators(t *testing.T) {
	t.Run("count_cap", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "0", "2", "0")
		clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return clock }
		f := newRetainedBudgetFixture(t, clock)
		ctx := t.Context()

		l, gate := f.newGatedLifecycle(nowFn)
		co1 := f.newCoordinator("co1", gate, nowFn)
		co2 := f.newCoordinator("co2", gate, nowFn)
		co3 := f.newCoordinator("co3", gate, nowFn)
		l.coordinators["co1"] = co1
		l.coordinators["co2"] = co2
		l.coordinators["co3"] = co3

		// Routed commits on each coordinator (must be preserved).
		r1, r1Key := f.publishLayer("co1", CommitLayerGenerationKind, commitLayerID("co1"), 0, "r1", 500)
		r2, r2Key := f.publishLayer("co2", CommitLayerGenerationKind, commitLayerID("co2"), 0, "r2", 500)
		r3, r3Key := f.publishLayer("co3", CommitLayerGenerationKind, commitLayerID("co3"), 0, "r3", 500)
		f.setRoute("co1", r1, 0, store_sqlite.RouteActive)
		f.setRoute("co2", r2, 0, store_sqlite.RouteActive)
		f.setRoute("co3", r3, 0, store_sqlite.RouteActive)

		// Unrouted candidates:
		// T+0s: cOld (commit on co1) — oldest, BUT has fresh dirty child dFresh on co1!
		// T+10s: cOther (commit on co2) — older unrelated leaf -> MUST evict before cOld!
		// T+20s: dOther (dirty on co3 over r3) — second oldest leaf -> MUST evict to reach max=2!
		// T+30s: dFresh (dirty on co1 over cOld) — newest -> protects cOld!
		cOld, cOldKey := f.publishLayer("co1", CommitLayerGenerationKind, commitLayerID("co1"), 0, "c-old", 300)
		co1.retainCommit(ctx, cOldKey, cOld)

		clock = clock.Add(10 * time.Second)
		cOther, cOtherKey := f.publishLayer("co2", CommitLayerGenerationKind, commitLayerID("co2"), 0, "c-other", 300)
		co2.retainCommit(ctx, cOtherKey, cOther)

		clock = clock.Add(10 * time.Second)
		dOther, dOtherKey := f.publishLayer("co3", DirtyLayerGenerationKind, dirtyLayerID("co3"), r3, "d-other", 300)
		co3.retainDirty(ctx, dOtherKey, dOther)

		clock = clock.Add(10 * time.Second)
		dFresh, dFreshKey := f.publishLayer("co1", DirtyLayerGenerationKind, dirtyLayerID("co1"), cOld, "d-fresh", 300)
		co1.retainDirty(ctx, dFreshKey, dFresh)

		// Retain routed commits too.
		co1.retainCommit(ctx, r1Key, r1)
		co1.rememberRoutedCommit(r1)
		co2.retainCommit(ctx, r2Key, r2)
		co2.rememberRoutedCommit(r2)
		co3.retainCommit(ctx, r3Key, r3)
		co3.rememberRoutedCommit(r3)

		sweepUntilSettled(t, l)

		requireGenerationAbsent(t, f.store, cOther)
		requireGenerationAbsent(t, f.store, dOther)
		requireCatalogGenerationPresent(t, f.store, cOld)
		requireCatalogGenerationPresent(t, f.store, dFresh)
		for _, id := range []int64{r1, r2, r3} {
			requireCatalogGenerationPresent(t, f.store, id)
		}
	})

	t.Run("byte_cap", func(t *testing.T) {
		clock := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return clock }
		f := newRetainedBudgetFixture(t, clock)
		ctx := t.Context()
		f.ensureRowCounters()

		l, gate := f.newGatedLifecycle(nowFn)
		co1 := f.newCoordinator("co1", gate, nowFn)
		co2 := f.newCoordinator("co2", gate, nowFn)
		co3 := f.newCoordinator("co3", gate, nowFn)
		l.coordinators["co1"] = co1
		l.coordinators["co2"] = co2
		l.coordinators["co3"] = co3

		r1, r1Key := f.publishLayerWithRows("co1", CommitLayerGenerationKind, commitLayerID("co1"), 0, "br1", 4096, 12)
		f.setRoute("co1", r1, 0, store_sqlite.RouteActive)
		co1.retainCommit(ctx, r1Key, r1)
		co1.rememberRoutedCommit(r1)

		// Source bytes fit easily. Price the two newest payloads exactly.
		u1, u1Key := f.publishLayerWithRows("co1", CommitLayerGenerationKind, commitLayerID("co1"), 0, "u1", 600, 4)
		co1.retainCommit(ctx, u1Key, u1)
		clock = clock.Add(10 * time.Second)
		u2, u2Key := f.publishLayerWithRows("co2", CommitLayerGenerationKind, commitLayerID("co2"), 0, "u2", 600, 4)
		co2.retainCommit(ctx, u2Key, u2)
		clock = clock.Add(10 * time.Second)
		u3, u3Key := f.publishLayerWithRows("co3", CommitLayerGenerationKind, commitLayerID("co3"), 0, "u3", 400, 2)
		co3.retainCommit(ctx, u3Key, u3)
		isolateRetainedBudgetEnv(t, "0", "0", fmt.Sprint(f.indexedBytes(u2, u3)))

		sweepUntilSettled(t, l)

		requireGenerationAbsent(t, f.store, u1)
		requireCatalogGenerationPresent(t, f.store, u2)
		requireCatalogGenerationPresent(t, f.store, u3)
		requireCatalogGenerationPresent(t, f.store, r1)
	})

	t.Run("shared_commit_dedup", func(t *testing.T) {
		clock := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return clock }
		f := newRetainedBudgetFixture(t, clock)
		ctx := t.Context()
		f.ensureRowCounters()

		l, gate := f.newGatedLifecycle(nowFn)
		co1 := f.newCoordinator("co1", gate, nowFn)
		co2 := f.newCoordinator("co2", gate, nowFn)
		l.coordinators["co1"] = co1
		l.coordinators["co2"] = co2

		// Two holders of the same physical commit consume one slot and one payload.
		shared, sharedKey := f.publishLayerWithRows("co1", CommitLayerGenerationKind, commitLayerID("co1"), 0, "shared-dedup", 600, 4)
		co1.retainCommit(ctx, sharedKey, shared)
		clock = clock.Add(5 * time.Second)
		co2.retainCommit(ctx, sharedKey, shared)

		clock = clock.Add(5 * time.Second)
		other, otherKey := f.publishLayerWithRows("co2", CommitLayerGenerationKind, commitLayerID("co2"), 0, "other-dedup", 300, 2)
		co2.retainCommit(ctx, otherKey, other)
		isolateRetainedBudgetEnv(t, "0", "2", fmt.Sprint(f.indexedBytes(shared, other)))

		retired, pending, err := l.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		require.Zero(t, retired)
		require.False(t, pending, "shared commit must count once toward count and byte budgets")
		requireCatalogGenerationPresent(t, f.store, shared)
		requireCatalogGenerationPresent(t, f.store, other)

		// Now drop cap to 1: shared (oldest max lastUsedAt = T+5s vs other T+10s)
		// evicts from BOTH holders and is then owed and retired cleanly.
		t.Setenv("GORTEX_RETAINED_LAYERS_MAX", "1")
		retired = sweepUntilSettled(t, l)
		require.Equal(t, 1, retired)
		requireGenerationAbsent(t, f.store, shared)
		requireCatalogGenerationPresent(t, f.store, other)
	})
}

func newCheckoutCostFixture(t testing.TB) (*retainedBudgetFixture, *CheckoutLifecycle, *CheckoutCoordinator) {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	f := newRetainedBudgetFixture(t, time.Unix(1_800_000_000, 0))
	now := func() time.Time { return f.now }
	l, gate := f.newGatedLifecycle(now)
	c := f.newCoordinator("live", gate, now)
	c.familyID = f.familyID
	c.retain = 8
	l.coordinators[c.checkoutID] = c
	return f, l, c
}

func (f *retainedBudgetFixture) ensureRowCounters() {
	f.t.Helper()
	f.t.Setenv("GORTEX_SQLITE_ROW_COUNTERS", "1")
	require.NoError(f.t, f.store.EnsureRowCounters(f.t.Context()))
	require.True(f.t, f.store.RowCountersReady())
}

func (f *retainedBudgetFixture) indexedBytes(ids ...int64) int64 {
	f.t.Helper()
	batch, err := f.catalog.GenerationPayloadCosts(f.t.Context(), ids)
	require.NoError(f.t, err)
	require.Equal(f.t, len(ids), batch.Known)
	var total int64
	for _, cost := range batch.Costs {
		total += cost.IndexedBytesEstimate
	}
	return total
}

func (f *retainedBudgetFixture) keepCommit(c *CheckoutCoordinator, base int64, label string, nodes int) int64 {
	f.t.Helper()
	id, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), base, label, 1024, nodes)
	c.retainCommit(f.t.Context(), key, id)
	return id
}

func TestRetainedBudgetDefaultIsSharedAcrossCheckouts(t *testing.T) {
	isolateRetainedBudgetEnv(t, "0", "", "")
	f, l, first := newCheckoutCostFixture(t)
	f.ensureRowCounters()
	second := f.newCoordinator("second", l.buildGate(), func() time.Time { return f.now })
	l.coordinators[second.checkoutID] = second
	coords := []*CheckoutCoordinator{first, second}
	shared, key := f.publishLayerWithRows(first.checkoutID, CommitLayerGenerationKind, commitLayerID(first.checkoutID), 0, "shared", 1024, 1)
	first.retainCommit(t.Context(), key, shared)
	second.retainCommit(t.Context(), key, shared)
	f.now = f.now.Add(time.Second)
	other := f.keepCommit(second, 0, "other", 1)
	// Scale only the maintained counts: two physical GiB, three holders.
	for _, id := range []int64{shared, other} {
		execRetainedTestSQL(t, f.store, "UPDATE generation_row_counts SET nodes=? WHERE view_gen=?", (1<<30)/store_sqlite.IndexedNodeCostBytes, id)
	}
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.Empty(t, l.owed, "a shared generation must not be charged twice")
	f.now = f.now.Add(time.Second)
	extra := f.keepCommit(first, 0, "extra", 1)
	// Neither checkout exceeds 2 GiB on its own. Together they now do.
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.Equal(t, map[int64]struct{}{shared: {}}, l.owed)
	require.False(t, first.holdsRetainedOrRouted(shared))
	require.False(t, second.holdsRetainedOrRouted(shared))
	require.True(t, first.holdsRetainedOrRouted(extra))
	require.True(t, second.holdsRetainedOrRouted(other))
}

func TestRetainedBudgetEqualSourceBytesDifferentIndexedCostAndDedicatedBase(t *testing.T) {
	f, l, c := newCheckoutCostFixture(t)
	f.ensureRowCounters()
	base, _ := f.publishLayerWithRows("owner-primary", DedicatedBaseGenerationKind, "", 0, "base", 1024, 50)
	dense := f.keepCommit(c, base, "dense", 12)
	light := f.keepCommit(c, base, "light", 2)
	hot := f.keepCommit(c, 0, "hot", 20)
	f.setRoute(c.checkoutID, hot, 0, store_sqlite.RouteActive)
	isolateRetainedBudgetEnv(t, "0", "0", fmt.Sprint(f.indexedBytes(dense, light)))
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
	require.Empty(t, l.owed, "neither the dedicated base nor the active route is chargeable")
	t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", fmt.Sprint(f.indexedBytes(light)))
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
	require.Equal(t, map[int64]struct{}{dense: {}}, l.owed)
	require.True(t, c.holdsRetainedOrRouted(light))
	require.True(t, c.holdsRetainedOrRouted(hot))
}

func TestRetainedBudgetSharedParentUncachedAndRoutedExclusion(t *testing.T) {
	for _, mode := range []string{"cached", "uncached_commit", "uncached_dirty"} {
		t.Run(mode, func(t *testing.T) {
			f, l, c := newCheckoutCostFixture(t)
			f.ensureRowCounters()
			var parent, first, last int64
			if mode == "uncached_dirty" {
				root := f.keepCommit(c, 0, "root", 2)
				f.setRoute(c.checkoutID, root, 0, store_sqlite.RouteActive)
				dirty := func(base int64, label string, nodes int) (int64, string) {
					return f.publishLayerWithRows(c.checkoutID, DirtyLayerGenerationKind, dirtyLayerID(c.checkoutID), base, label, 1024, nodes)
				}
				parent, _ = dirty(root, "dirty", 12)
				var key string
				first, key = dirty(parent, "first", 2)
				c.retainDirty(t.Context(), key, first)
				last, key = dirty(parent, "last", 2)
				c.retainDirty(t.Context(), key, last)
			} else {
				var key string
				parent, key = f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), 0, "parent", 1024, 12)
				if mode == "cached" {
					c.retainCommit(t.Context(), key, parent)
				}
				first = f.keepCommit(c, parent, "first", 2)
				last = f.keepCommit(c, parent, "last", 2)
			}
			spare := f.keepCommit(c, 0, "spare", 2)
			isolateRetainedBudgetEnv(t, "0", "0", fmt.Sprint(f.indexedBytes(parent, first, last, spare)))
			require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
			require.Empty(t, l.owed, "shared parent must be priced only once")
			// Crediting the parent on the first release would leave last; never
			// crediting it would evict spare too. Cached parents need their own eviction.
			t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", fmt.Sprint(f.indexedBytes(last, spare)))
			require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
			want := map[int64]struct{}{first: {}, last: {}}
			if mode == "cached" {
				want[parent] = struct{}{}
			}
			require.Equal(t, want, l.owed)
			require.True(t, c.holdsRetainedOrRouted(spare))
		})
	}

	for _, pin := range []string{"live", "dormant", "parked_route", "parked_cache"} {
		t.Run(pin, func(t *testing.T) {
			f, l, c := newCheckoutCostFixture(t)
			f.ensureRowCounters()
			base, _ := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), 0, "borrowed", 1024, 12)
			shared, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), base, "shared", 1024, 12)
			c.retainCommit(t.Context(), key, shared)
			first := f.keepCommit(c, base, "first", 2)
			last := f.keepCommit(c, base, "last", 2)
			spare := f.keepCommit(c, 0, "spare", 2)
			switch pin {
			case "live":
				f.setRoute(c.checkoutID, shared, 0, store_sqlite.RouteActive)
			case "dormant":
				c.familyID = "" // resolve the family from the catalog
				f.setRoute("other", shared, 0, store_sqlite.RouteActive)
			default:
				layers := parkedCoordinatorLayers{routedCommit: shared}
				if pin == "parked_cache" {
					layers.routedCommit, _ = f.publishLayer("other", CommitLayerGenerationKind, commitLayerID("other"), 0, "other", 0)
					layers.retained = []retainedCommitLayer{{key: key, generationID: shared}}
					layers.retainedMeta = map[int64]retainedLayerMeta{shared: {lastUsedAt: f.now}}
				}
				f.setRoute("other", layers.routedCommit, 0, store_sqlite.RouteActive)
				l.parked = map[string]*parkedCheckout{"other": {layers: layers}}
			}
			isolateRetainedBudgetEnv(t, "1h", "0", fmt.Sprint(f.indexedBytes(first, last, spare)))
			require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
			require.Empty(t, l.owed, "neither shared nor its borrowed base belongs to this budget")
			t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", fmt.Sprint(f.indexedBytes(last, spare)))
			require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
			require.Equal(t, map[int64]struct{}{first: {}}, l.owed)
			require.True(t, c.holdsRetainedOrRouted(shared))
		})
	}
}

func TestRetainedBudgetDormantLeafAndParkedCache(t *testing.T) {
	f, l, c := newCheckoutCostFixture(t)
	f.ensureRowCounters()
	routed := f.keepCommit(c, 0, "routed", 4)
	parked, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), 0, "parked", 1024, 4)
	c.retainCommit(t.Context(), key, parked)
	cold := f.keepCommit(c, 0, "cold", 2)
	f.setRoute("dormant", routed, 0, store_sqlite.RouteActive)
	l.parked = map[string]*parkedCheckout{"sleeping": {layers: parkedCoordinatorLayers{
		retained:     []retainedCommitLayer{{key: key, generationID: parked}},
		retainedMeta: map[int64]retainedLayerMeta{parked: {lastUsedAt: f.now}},
	}}}
	limit := f.indexedBytes(cold)
	isolateRetainedBudgetEnv(t, "1h", "0", fmt.Sprint(limit))
	coords := l.registeredCoordinators()
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.Empty(t, l.owed)
	t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", fmt.Sprint(limit-1))
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.Equal(t, map[int64]struct{}{cold: {}}, l.owed)
	require.True(t, c.holdsRetainedOrRouted(routed))
	require.True(t, c.holdsRetainedOrRouted(parked))
}

func TestRetainedBudgetMissingAccountingAndRowCounterActivation(t *testing.T) {
	t.Run("activation", func(t *testing.T) {
		f, l, c := newCheckoutCostFixture(t)
		isolateRetainedBudgetEnv(t, "1h", "0", "1")
		expired := f.keepCommit(c, 0, "expired", 2)
		f.now = f.now.Add(2 * time.Hour)
		old := f.keepCommit(c, 0, "old", 2)
		fresh := f.keepCommit(c, 0, "fresh", 2)
		hot := f.keepCommit(c, 0, "hot", 2)
		f.setRoute(c.checkoutID, hot, 0, store_sqlite.RouteActive)
		coords := l.registeredCoordinators()
		require.False(t, f.store.RowCountersReady())
		require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
		require.Equal(t, map[int64]struct{}{expired: {}}, l.owed, "TTL only")
		t.Setenv("GORTEX_RETAINED_LAYERS_MAX", "1")
		require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
		require.Equal(t, map[int64]struct{}{expired: {}, old: {}}, l.owed, "count still enforced")
		require.False(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
		f.ensureRowCounters()
		require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
		require.Contains(t, l.owed, fresh)
		require.NotContains(t, l.owed, hot)
		require.False(t, l.evictRetainedCoordinatorLayers(t.Context(), coords), "bypass is one-shot")
	})
	for _, mode := range []string{"disabled", "all_routed", "negative_counter"} {
		t.Run(mode, func(t *testing.T) {
			f, l, c := newCheckoutCostFixture(t)
			isolateRetainedBudgetEnv(t, "0", "0", "1")
			id := f.keepCommit(c, 0, "keep", 2)
			var known int64
			switch mode {
			case "disabled":
				t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", "off")
			case "all_routed":
				f.setRoute(c.checkoutID, id, 0, store_sqlite.RouteActive)
			case "negative_counter":
				known = f.keepCommit(c, 0, "known", 2)
				f.ensureRowCounters()
				execRetainedTestSQL(t, f.store, `UPDATE generation_row_counts SET nodes=-1 WHERE view_gen=?`, id)
			}
			coords := l.registeredCoordinators()
			require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
			require.True(t, c.holdsRetainedOrRouted(id))
			if known != 0 {
				require.Contains(t, l.owed, known, "known lower bound alone exceeds the cap")
			} else {
				f.ensureRowCounters()
			}
			require.False(t, l.evictRetainedCoordinatorLayers(t.Context(), coords), "no readiness bypass")
		})
	}
}

func TestRetainedBudgetGapWhileInteractiveReadersBusy(t *testing.T) {
	for _, mode := range []string{"indexed", "count only"} {
		t.Run(mode, func(t *testing.T) {
			f, l, c := newCheckoutCostFixture(t)
			f.ensureRowCounters()
			c.familyID = "" // the sibling check also needs the catalog's checkout row
			root := f.keepCommit(c, 0, "root", 2)
			gap, _ := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), root, "gap", 1024, 8)
			tip := f.keepCommit(c, gap, "tip", 2)
			if mode == "indexed" {
				// The two cached commits alone fit. Only reading the uncached
				// parent can prove the excess and charge the tip correctly.
				isolateRetainedBudgetEnv(t, "0", "0", fmt.Sprint(f.indexedBytes(root, tip)))
			} else {
				isolateRetainedBudgetEnv(t, "0", "1", "off")
			}
			// Hold real foreground transactions until another reader queues.
			// A sweep that uses the same pool will time out without evicting.
			waits := func() int64 {
				var snap viewmetrics.Snapshot
				f.store.AppendReaderPoolMetrics(&snap)
				return snap.Durations["store_reader_wait_seconds{pool=interactive}"].Count
			}
			before := waits()
			release := make(chan struct{})
			var readers sync.WaitGroup
			defer func() { close(release); readers.Wait() }()
			for range 16 {
				readers.Go(func() {
					if err := f.store.WithFileEditingContextReader(t.Context(), func(context.Context, graph.FileEditingContextRows) error {
						<-release
						return nil
					}); err != nil {
						t.Errorf("hold foreground reader: %v", err)
					}
				})
			}
			require.Eventually(t, func() bool { return waits() > before }, 5*time.Second, time.Millisecond)
			require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
			require.Equal(t, map[int64]struct{}{tip: {}}, l.owed)
			require.True(t, c.holdsRetainedOrRouted(root))
		})
	}
}

func TestRetainedBudgetSnapshotFollowsMovedSlots(t *testing.T) {
	f, l, c := newCheckoutCostFixture(t)
	f.ensureRowCounters()
	stale := f.keepCommit(c, 0, "stale", 2)
	c.rememberRoutedCommit(stale)
	parent := f.keepCommit(c, 0, "borrowed", 2)
	// Neither current slot is in the coordinator snapshot. The route alone
	// must supply their shapes and protect the commit's cached ancestor.
	commit, _ := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), parent, "moved", 100, 3)
	dirty, _ := f.publishLayerWithRows(c.checkoutID, DirtyLayerGenerationKind, dirtyLayerID(c.checkoutID), commit, "edited", 100, 4)
	f.setRoute(c.checkoutID, commit, dirty, store_sqlite.RouteActive)
	f.setRoute("other", commit, 0, store_sqlite.RouteActive)
	checkouts := []string{"missing", c.checkoutID, "other", c.checkoutID}
	for len(checkouts) < 512 {
		checkouts = append(checkouts, fmt.Sprintf("absent-%d", len(checkouts)))
	}
	checkouts = append(checkouts, "other")
	for _, price := range []bool{false, true} {
		snap, err := f.catalog.RetainedLayerSnapshot(t.Context(), checkouts, []int64{stale, parent, stale, 999999}, price)
		require.NoError(t, err)
		require.Equal(t, map[string]store_sqlite.RetainedLayerRoute{
			c.checkoutID: {CommitGenerationID: commit, DirtyGenerationID: dirty}, "other": {CommitGenerationID: commit},
		}, snap.Routes)
		require.Len(t, snap.Layers, 4)
		require.True(t, snap.Layers[parent].HasChildren)
		require.Equal(t, store_sqlite.ViewGenerationReady, snap.Layers[dirty].State)
		if price {
			require.Equal(t, parent, snap.Layers[commit].BaseGenerationID)
			require.Equal(t, commit, snap.Layers[dirty].BaseGenerationID)
			require.Equal(t, f.indexedBytes(commit, dirty), snap.Layers[commit].Cost.IndexedBytesEstimate+snap.Layers[dirty].Cost.IndexedBytesEstimate)
		}
	}
	isolateRetainedBudgetEnv(t, "0", "0", "1")
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
	require.Equal(t, map[int64]struct{}{stale: {}}, l.owed)
	require.True(t, c.holdsRetainedOrRouted(parent))
	require.True(t, l.anyRegisteredCoordinatorRoutedHint(commit))
	require.True(t, l.anyRegisteredCoordinatorRoutedHint(dirty))
}

func TestRetainedBudgetFlatSharedHolderExpiry(t *testing.T) {
	f, l, c := newCheckoutCostFixture(t)
	f.ensureRowCounters()
	other := f.newCoordinator("second", l.buildGate(), func() time.Time { return f.now })
	l.coordinators[other.checkoutID] = other
	base, _ := f.publishLayerWithRows("owner-primary", DedicatedBaseGenerationKind, "", 0, "primary", 1024, 50)
	id, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), base, "shared", 1024, 4)
	c.retainCommit(t.Context(), key, id)
	f.now = f.now.Add(time.Minute)
	other.retainCommit(t.Context(), key, id)
	isolateRetainedBudgetEnv(t, "2m", "1", fmt.Sprint(f.indexedBytes(id)))
	coords := []*CheckoutCoordinator{other, c}
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.True(t, c.holdsRetainedOrRouted(id))
	require.True(t, other.holdsRetainedOrRouted(id))
	f.now = f.now.Add(time.Minute)
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.False(t, c.holdsRetainedOrRouted(id), "one expired holder cannot be masked by a newer one")
	require.True(t, other.holdsRetainedOrRouted(id))
	require.Empty(t, l.owed)
	f.now = f.now.Add(time.Minute)
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.Equal(t, map[int64]struct{}{id: {}}, l.owed)
}

func TestRetainedBudgetConcurrentRouteMoveAndResurrection(t *testing.T) {
	f, l, c := newCheckoutCostFixture(t)
	f.ensureRowCounters()
	isolateRetainedBudgetEnv(t, "0", "0", "1")
	parent := f.keepCommit(c, 0, "parent", 2)
	mid, _ := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), parent, "mid", 1024, 2)
	tip := f.keepCommit(c, mid, "tip", 2)
	other := f.keepCommit(c, 0, "other", 2)
	l.retainedSweep.beforeApply = func() {
		f.setRoute(c.checkoutID, tip, 0, store_sqlite.RouteActive)
		c.rememberRoutedCommit(tip)
	}
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
	require.Equal(t, map[int64]struct{}{other: {}}, l.owed)
	require.True(t, c.holdsRetainedOrRouted(parent))
	require.True(t, c.holdsRetainedOrRouted(tip))
}

const retainedTraceBytes = int64(23552) // eight nodes, seven edges, one file

func (f *retainedBudgetFixture) traceCommit(c *CheckoutCoordinator, base int64, label string) retainedCommitLayer {
	id, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), base, label, 1024, 8)
	c.retainCommit(f.t.Context(), key, id)
	return retainedCommitLayer{key: key, generationID: id}
}

func (f *retainedBudgetFixture) routeTraceCommit(c *CheckoutCoordinator, id int64) {
	require.NoError(f.t, f.catalog.UpsertCheckoutRoute(f.t.Context(), store_sqlite.CheckoutRoute{
		CheckoutID: c.checkoutID, GraphID: f.graphID, CommitGenerationID: id, State: store_sqlite.RouteActive,
	}))
	c.rememberRoutedCommit(id)
}

func BenchmarkRetainedLayerBudgetSweep(b *testing.B) {
	for _, tc := range []struct {
		name, budget string
		routedOnly   bool
		afterSwitch  bool
		wantEviction bool
	}{
		{name: "IdleAllRouted", budget: "1", routedOnly: true},
		{name: "DueAllRouted", budget: "1", routedOnly: true},
		{name: "UnroutedDefault"},
		{name: "UnroutedUnderBudget", budget: fmt.Sprint(retainedTraceBytes)},
		{name: "UnroutedOverBudget", budget: "1", wantEviction: true},
		{name: "FreshSoftPressure", budget: fmt.Sprint(retainedTraceBytes - 1), afterSwitch: true},
		{name: "FreshForcedPressure", budget: fmt.Sprint(retainedTraceBytes * 4 / 5), afterSwitch: true, wantEviction: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			f, l, c := newCheckoutCostFixture(b)
			f.ensureRowCounters()
			isolateRetainedBudgetEnv(b, "0", "0", tc.budget)
			base, _ := f.publishLayerWithRows("owner-primary", DedicatedBaseGenerationKind, "", 0, "base", 1024, 50)
			routed := f.traceCommit(c, base, "hot")
			f.routeTraceCommit(c, routed.generationID)
			require.Equal(b, retainedTraceBytes, f.indexedBytes(routed.generationID))
			coords := l.registeredCoordinators()
			idle := tc.name == "IdleAllRouted"
			var standby retainedCommitLayer
			if !tc.routedOnly {
				standby = f.traceCommit(c, base, "old")
			}
			if !tc.afterSwitch {
				// Steady sweeps, including the idle throttle, start after the first pass.
				require.True(b, l.evictRetainedCoordinatorLayers(b.Context(), coords))
			}
			_, evicted := l.owed[standby.generationID]
			b.ReportAllocs()
			for b.Loop() {
				if !idle {
					f.now = f.now.Add(retainedLayerSweepEvery)
				}
				if evicted || tc.afterSwitch {
					// Reuse the two published rows. Only the trace times route writes,
					// real rebuilds and durable retirement.
					b.StopTimer()
					if evicted {
						delete(l.owed, standby.generationID)
						c.retainCommit(b.Context(), standby.key, standby.generationID)
					}
					if tc.afterSwitch {
						routed, standby = standby, routed
						f.routeTraceCommit(c, routed.generationID)
					}
					b.StartTimer()
				}
				if l.evictRetainedCoordinatorLayers(b.Context(), coords) == idle {
					b.Fatal("unexpected sweep throttle")
				}
				if _, evicted = l.owed[standby.generationID]; evicted != tc.wantEviction {
					b.Fatalf("standby eviction = %t, want %t", evicted, tc.wantEviction)
				}
			}
		})
	}
}

func BenchmarkRetainedLayerBranchSwitchTrace(b *testing.B) {
	for _, tc := range []struct {
		name, budget string
		churn        bool
		wantRebuilds int // previously visited branches per measured cycle
	}{
		{name: "Default"},
		{name: "ExactFit", budget: fmt.Sprint(retainedTraceBytes)},
		{name: "SoftPressure", budget: fmt.Sprint(retainedTraceBytes - 1)},
		// One overlay exceeds even the 125% ceiling by one byte.
		{name: "ForcedPressure", budget: fmt.Sprint(retainedTraceBytes * 4 / 5), wantRebuilds: 2},
		// Two displaced overlays fit in the grace band, never three.
		{name: "ColdChurn", budget: fmt.Sprint(2*retainedTraceBytes - 1), churn: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkRetainedSwitchTrace(b, tc.budget, tc.churn, tc.wantRebuilds)
		})
	}
}

func benchmarkRetainedSwitchTrace(b *testing.B, budget string, churn bool, wantRebuilds int) {
	// Keep the WAL-index fallback in a single incarnation across the trace.
	b.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	b.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	f, l, c := newCheckoutCostFixture(b)
	f.ensureRowCounters()
	isolateRetainedBudgetEnv(b, "0", "0", budget)
	base, _ := f.publishLayerWithRows("owner-primary", DedicatedBaseGenerationKind, "", 0, "base", 1024, 50)
	primary, found, err := f.catalog.GetDedicatedGraph(b.Context(), f.graphID)
	require.NoError(b, err)
	require.True(b, found)
	primary.IsPrimaryBase, primary.ActiveGenerationID = true, base
	require.NoError(b, f.catalog.UpsertDedicatedGraph(b.Context(), primary))
	a := f.traceCommit(c, base, "A")
	other := f.traceCommit(c, base, "B")
	require.Equal(b, retainedTraceBytes, f.indexedBytes(a.generationID))
	require.Equal(b, retainedTraceBytes, f.indexedBytes(other.generationID))
	f.routeTraceCommit(c, a.generationID)
	sweepUntilSettled(b, l)
	coords := l.registeredCoordinators()
	type totals struct {
		hits, rebuilt, coldBuilds, evictions, retired int
		rebuildTime, coldBuildTime                    time.Duration
	}
	var measured totals
	route := func(id int64) {
		f.routeTraceCommit(c, id)
		// Count actual drops, including an older cold branch rather than
		// just the last displacement or unrelated durable retirement debt.
		before := len(c.retained)
		require.True(b, l.evictRetainedCoordinatorLayers(b.Context(), coords))
		measured.evictions += before - len(c.retained)
		if churn && len(c.retained) > 3 {
			b.Fatalf("retained %d overlays, want at most one routed and two unrouted", len(c.retained))
		}
		measured.retired += sweepUntilSettled(b, l)
	}
	switchTo := func(label, key string) {
		f.now = f.now.Add(retainedLayerSweepEvery)
		id, hit := c.cachedCommit(b.Context(), key)
		if hit {
			measured.hits++
		} else {
			start := time.Now()
			id = f.traceCommit(c, base, label).generationID
			measured.rebuildTime += time.Since(start)
			measured.rebuilt++
		}
		route(id)
	}
	var coldSerial int
	var previousCold int64
	cycle := func() {
		if churn {
			// A -> unique cold branch -> A -> B -> A. First visits are
			// compulsory builds, not failures to reuse a hot branch.
			coldSerial++
			f.now = f.now.Add(retainedLayerSweepEvery)
			start := time.Now()
			cold := f.traceCommit(c, base, fmt.Sprintf("cold-%d", coldSerial))
			measured.coldBuildTime += time.Since(start)
			measured.coldBuilds++
			route(cold.generationID)
			if previousCold != 0 && c.holdsRetainedOrRouted(previousCold) {
				b.Fatalf("previous cold branch %d survived the next cold checkout", previousCold)
			}
			previousCold = cold.generationID
			switchTo("A", a.key)
		}
		switchTo("B", other.key)
		switchTo("A", a.key)
	}
	// Initially B has never been routed and can be evicted even at soft
	// pressure. Warm a full cycle, including the first cold visit if any.
	cycle()
	measured = totals{}
	before := f.store.WriteMark()
	b.ReportAllocs()
	for b.Loop() {
		cycle()
	}
	io := f.store.WriteMark().Since(before)
	require.False(b, io.WALReset)
	if churn {
		require.Equal(b, b.N, measured.coldBuilds)
		live, err := f.catalog.ListViewGenerations(b.Context(), store_sqlite.ViewGenerationFilter{CheckoutID: c.checkoutID})
		require.NoError(b, err)
		require.LessOrEqual(b, len(live), 3, "cold generations must also leave the catalog")
	}
	require.Equal(b, wantRebuilds*b.N, measured.rebuilt)
	require.Equal(b, 2*b.N+measured.coldBuilds-measured.rebuilt, measured.hits)
	require.Equal(b, measured.rebuilt+measured.coldBuilds, measured.evictions)
	require.Equal(b, measured.evictions, measured.retired)
	n := float64(b.N)
	b.ReportMetric(float64(measured.hits)/n, "reuse_hits/op")
	b.ReportMetric(float64(measured.evictions)/n, "eligible_evictions/op")
	b.ReportMetric(float64(measured.retired)/n, "retired/op")
	b.ReportMetric(float64(measured.rebuilt)/n, "rebuilds/op")
	b.ReportMetric(float64(measured.rebuildTime.Nanoseconds())/n, "rebuild_ns/op")
	if churn {
		b.ReportMetric(float64(measured.coldBuilds)/n, "cold_builds/op")
		b.ReportMetric(float64(measured.coldBuildTime.Nanoseconds())/n, "cold_build_ns/op")
	}
	b.ReportMetric(float64(io.WALBytes())/n, "wal_bytes/op")
	b.ReportMetric(float64(io.WriterMainWriteBytes+io.OtherMainWriteBytes)/n, "main_bytes/op")
	b.ReportMetric(float64(io.Rows.Total())/n, "rows_written/op")
	b.ReportMetric(float64(io.Transactions)/n, "transactions/op")
}

func TestRetainedEvictionProtectsActiveDirtyChainAncestorsAndEvictsUnroutedChainsLeafFirst(t *testing.T) {
	ctx := t.Context()

	t.Run("active_dirty_chain_protected", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "10m", "1", "0")
		clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return clock }
		f := newRetainedBudgetFixture(t, clock)
		l, gate := f.newGatedLifecycle(nowFn)
		c := f.newCoordinator("co", gate, nowFn)
		l.coordinators["co"] = c

		cRouted, cKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "ac-c", 0)
		d1, d1Key := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), cRouted, "ac-d1", 0)
		d2, d2Key := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), d1, "ac-d2", 0)
		d3, d3Key := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), d2, "ac-d3", 0)
		f.setRoute("co", cRouted, d3, store_sqlite.RouteActive)

		c.retainCommit(ctx, cKey, cRouted)
		c.retainDirty(ctx, d1Key, d1)
		c.retainDirty(ctx, d2Key, d2)
		c.retainDirty(ctx, d3Key, d3)
		c.rememberRoutedCommit(cRouted)
		c.rememberRoutedDirty(d3)

		beforeMetrics := viewmetrics.Read()
		clock = clock.Add(30 * time.Minute)
		retired, pending, err := l.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		require.Zero(t, retired)
		require.False(t, pending)
		require.Zero(t, counterDeltaKey(beforeMetrics, viewmetrics.Read(), viewmetrics.GenerationRetireRefusedTotal+"{reason="+viewmetrics.RefusedBased+"}"))
		for _, id := range []int64{cRouted, d1, d2, d3} {
			requireCatalogGenerationPresent(t, f.store, id)
		}
	})

	t.Run("preferred_parent_and_unrouted_commit_protected", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "10m", "1", "0")
		clock := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return clock }
		f := newRetainedBudgetFixture(t, clock)
		l, gate := f.newGatedLifecycle(nowFn)
		c := f.newCoordinator("co", gate, nowFn)
		l.coordinators["co"] = c

		cActive, cActiveKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "p-active-c", 0)
		f.setRoute("co", cActive, 0, store_sqlite.RouteActive)
		cPref, cPrefKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "p-c", 0)
		dPrefBase, dPrefBaseKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), cPref, "p-d-base", 0)
		dPref, dPrefKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), dPrefBase, "p-d-top", 0)

		c.retainCommit(ctx, cPrefKey, cPref)
		c.retainCommit(ctx, cActiveKey, cActive)
		c.retainDirty(ctx, dPrefBaseKey, dPrefBase)
		c.retainDirty(ctx, dPrefKey, dPref)
		c.rememberRoutedCommit(cActive)
		c.setPreferredDirtyParent(dPref, "test")

		clock = clock.Add(30 * time.Minute)
		retired, pending, err := l.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		require.Zero(t, retired)
		require.False(t, pending)
		for _, id := range []int64{cPref, dPrefBase, dPref} {
			requireCatalogGenerationPresent(t, f.store, id)
			require.True(t, c.holdsRetainedOrRouted(id))
		}
	})

	t.Run("gap_collapsing_unrouted_chain_leaf_first", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "10m", "0", "0")
		clock := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return clock }
		f := newRetainedBudgetFixture(t, clock)
		l, gate := f.newGatedLifecycle(nowFn)
		c := f.newCoordinator("co", gate, nowFn)
		l.coordinators["co"] = c

		cRouted, cKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "gap-c", 0)
		f.setRoute("co", cRouted, 0, store_sqlite.RouteActive)
		c.retainCommit(ctx, cKey, cRouted)
		c.rememberRoutedCommit(cRouted)

		d1, d1Key := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), cRouted, "gap-d1", 0)
		d2, _ := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), d1, "gap-d2-unretained", 0)
		d3, d3Key := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), d2, "gap-d3", 0)

		// D1 retained at T+0; D2 NOT retained; D3 retained at T+8m.
		c.retainDirty(ctx, d1Key, d1)
		clock = clock.Add(8 * time.Minute)
		c.retainDirty(ctx, d3Key, d3)

		// At T+12m: D1 is past 10m TTL, D3 is within TTL (4m old). Gap-collapsing
		// DAG links D1 -> D3 so NEITHER is evicted.
		clock = clock.Add(4 * time.Minute)
		require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))
		require.True(t, c.holdsRetainedOrRouted(d1), "D1 must stay protected under fresh retained descendant D3 across unretained gap D2")
		require.True(t, c.holdsRetainedOrRouted(d3))

		// Under tight budget (MAX=1, TTL=0): leaf D3 must be evicted first, NOT parent D1.
		isolateRetainedBudgetEnv(t, "0", "1", "0")
		require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))
		require.False(t, c.holdsRetainedOrRouted(d3), "leaf D3 must evict before parent D1")
		require.True(t, c.holdsRetainedOrRouted(d1), "parent D1 must stay under MAX=1 once leaf D3 evicts")
	})

	t.Run("synthetic_key_and_unrooted_dirty_field5_resolution", func(t *testing.T) {
		isolateRetainedBudgetEnv(t, "10m", "0", "0")
		clock := time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC)
		nowFn := func() time.Time { return clock }
		f := newRetainedBudgetFixture(t, clock)
		l, gate := f.newGatedLifecycle(nowFn)
		c := f.newCoordinator("co", gate, nowFn)
		l.coordinators["co"] = c

		cActive, cActiveKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "syn-active-c", 0)
		dActive, dActiveKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), cActive, "syn-active-d", 0)
		f.setRoute("co", cActive, dActive, store_sqlite.RouteActive)
		c.retainCommit(ctx, cActiveKey, cActive)
		c.retainDirty(ctx, dActiveKey, dActive)
		c.rememberRoutedCommit(cActive)
		c.rememberRoutedDirty(dActive)

		// (1) Unrouted dirty entry with synthetic key (commitID == 0, flat HasChildren == false)
		// rooted on cOld (which is fresh/alive in c.retained -> synthetic dirty protects cOld!).
		cOld, cOldKey := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "syn-c-old", 0)
		dSyn, _ := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), cOld, "syn-d", 0)
		c.retainCommit(ctx, cOldKey, cOld)

		// (2) Unprotected !rooted-style dirty entry whose field 5 holds protected
		// dirty parent dActive (not in aliveCommits) rooted on cActive (in aliveCommits),
		// AND another !rooted-style dirty entry rooted on an evicted commit cGone (not in aliveCommits).
		dOverActive, dOverActiveKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), dActive, "over-active-d", 0)
		cGone, _ := f.publishLayer("co", CommitLayerGenerationKind, commitLayerID("co"), 0, "syn-c-gone", 0)
		dGoneBase, _ := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), cGone, "gone-base-d", 0)
		dGoneTop, dGoneTopKey := f.publishLayer("co", DirtyLayerGenerationKind, dirtyLayerID("co"), dGoneBase, "gone-top-d", 0)

		// Retain cOld at T+0 (will expire at T+11m); retain dSyn, dOverActive, dGoneTop at T+6m (not expired at T+11m).
		clock = clock.Add(6 * time.Minute)
		c.retainDirty(ctx, "synthetic-key-no-nulls", dSyn)
		c.retainDirty(ctx, dOverActiveKey, dOverActive)
		c.retainDirty(ctx, dGoneTopKey, dGoneTop)

		clock = clock.Add(5 * time.Minute) // T+11m: cOld past 10m TTL, dirty entries only 5m old.
		require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))

		// Phase 4 resolved dSyn's root commit = cOld -> fresh dSyn protects expired cOld!
		require.True(t, c.holdsRetainedOrRouted(dSyn))
		require.True(t, c.holdsRetainedOrRouted(cOld), "fresh synthetic-key dirty child must protect its root commit cOld")
		// Phase 4 resolved dOverActive's root commit = cActive (in aliveCommits) -> NOT evicted as orphan!
		require.True(t, c.holdsRetainedOrRouted(dOverActive), "chained dirty over protected dActive rooted on alive cActive must not be falsely evicted as orphan")
		// Phase 4 resolved dGoneTop's root commit = cGone (NOT in aliveCommits) -> evicted as orphan!
		require.False(t, c.holdsRetainedOrRouted(dGoneTop), "chained dirty rooted on evicted commit cGone must be evicted as orphan")
	})

	t.Run("dirty_chain_depth_and_cycle_boundaries", func(t *testing.T) {
		clock := time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC)
		f := newRetainedBudgetFixture(t, clock)
		cRoot, _ := f.publishLayer("co-bound", CommitLayerGenerationKind, commitLayerID("co-bound"), 0, "bound-c", 0)

		// Build a depth-8 chain: D8 -> ... -> D1 -> cRoot.
		parent := cRoot
		chain := make([]int64, 0, maxChainWalkDepth+1)
		for i := 1; i <= maxChainWalkDepth; i++ {
			id, _ := f.publishLayer("co-bound", DirtyLayerGenerationKind, dirtyLayerID("co-bound"), parent, fmt.Sprintf("bound-d%d", i), 0)
			chain = append(chain, id)
			parent = id
		}
		members, root, err := dirtyChainMembersWith(ctx, f.catalog, chain[maxChainWalkDepth-1])
		require.NoError(t, err)
		require.Len(t, members, maxChainWalkDepth)
		require.Equal(t, cRoot, root)

		// Adding a 9th dirty layer fails closed with an error.
		d9, _ := f.publishLayer("co-bound", DirtyLayerGenerationKind, dirtyLayerID("co-bound"), chain[maxChainWalkDepth-1], "bound-d9", 0)
		_, _, err = dirtyChainMembersWith(ctx, f.catalog, d9)
		require.Error(t, err, "9-dirty-layer chain must fail closed")

		// Cyclic chain fails closed with an error.
		cyc1, _ := f.publishLayer("co-cyc", DirtyLayerGenerationKind, dirtyLayerID("co-cyc"), 0, "cyc1", 0)
		cyc2, _ := f.publishLayer("co-cyc", DirtyLayerGenerationKind, dirtyLayerID("co-cyc"), cyc1, "cyc2", 0)
		execRetainedTestSQL(t, f.store, `UPDATE view_generations SET base_generation_id=? WHERE generation_id=?`, cyc2, cyc1)
		_, _, err = dirtyChainMembersWith(ctx, f.catalog, cyc2)
		require.Error(t, err, "cyclic dirty chain must fail closed")
	})

	t.Run("borrowed_commit_over_commit_ancestry", func(t *testing.T) {
		// (a) Checkout A holds expired unrouted C1 while Checkout B actively routes C2 -> C1.
		t.Run("active_child_commit_protects_borrowed_parent", func(t *testing.T) {
			isolateRetainedBudgetEnv(t, "10m", "1", "0")
			clock := time.Date(2026, 6, 1, 17, 0, 0, 0, time.UTC)
			nowFn := func() time.Time { return clock }
			f := newRetainedBudgetFixture(t, clock)
			l, gate := f.newGatedLifecycle(nowFn)
			coA := f.newCoordinator("A", gate, nowFn)
			coB := f.newCoordinator("B", gate, nowFn)
			l.coordinators["A"] = coA
			l.coordinators["B"] = coB

			cAActive, cAActiveKey := f.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "a-active", 0)
			c1, c1Key := f.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "borrowed-c1", 0)
			c2, c2Key := f.publishLayer("B", CommitLayerGenerationKind, commitLayerID("B"), c1, "borrowed-c2", 0)
			f.setRoute("A", cAActive, 0, store_sqlite.RouteActive)
			f.setRoute("B", c2, 0, store_sqlite.RouteActive)

			coA.retainCommit(ctx, c1Key, c1)
			coA.retainCommit(ctx, cAActiveKey, cAActive)
			coA.rememberRoutedCommit(cAActive)
			coB.retainCommit(ctx, c2Key, c2)
			coB.rememberRoutedCommit(c2)

			beforeMetrics := viewmetrics.Read()
			clock = clock.Add(30 * time.Minute)
			retired, pending, err := l.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
			require.Zero(t, retired)
			require.False(t, pending)
			require.True(t, coA.holdsRetainedOrRouted(c1), "borrowed parent C1 must stay protected in A.retained while B routes C2")
			require.Zero(t, l.retirementParkedCount())
			require.Zero(t, counterDeltaKey(beforeMetrics, viewmetrics.Read(), viewmetrics.GenerationRetireRefusedTotal+"{reason="+viewmetrics.RefusedBased+"}"))
		})

		// (b) Unrouted C2 -> C1 across coordinators: C2 evicts strictly before C1
		// under TTL and tight count/byte budgets, and beforeApply touching C2 skips C1.
		t.Run("unrouted_child_commit_evicts_before_parent_and_resurrects_parent", func(t *testing.T) {
			clock := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)
			nowFn := func() time.Time { return clock }
			f := newRetainedBudgetFixture(t, clock)
			f.ensureRowCounters()
			l, gate := f.newGatedLifecycle(nowFn)
			coA := f.newCoordinator("A", gate, nowFn)
			coB := f.newCoordinator("B", gate, nowFn)
			l.coordinators["A"] = coA
			l.coordinators["B"] = coB

			// C1 is the older parent; only its indexed payload fits.
			c1, c1Key := f.publishLayerWithRows("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "unrouted-c1", 500, 2)
			c2, c2Key := f.publishLayerWithRows("B", CommitLayerGenerationKind, commitLayerID("B"), c1, "unrouted-c2", 500, 2)
			isolateRetainedBudgetEnv(t, "0", "1", fmt.Sprint(f.indexedBytes(c1)))
			coA.retainCommit(ctx, c1Key, c1)
			clock = clock.Add(10 * time.Second)
			coB.retainCommit(ctx, c2Key, c2)

			beforeMetrics := viewmetrics.Read()
			retired := sweepUntilSettled(t, l)
			require.Equal(t, 1, retired)
			requireGenerationAbsent(t, f.store, c2)
			requireCatalogGenerationPresent(t, f.store, c1)
			require.True(t, coA.holdsRetainedOrRouted(c1), "parent C1 must remain after leaf C2 satisfies MAX=1 and the indexed cap")
			require.Zero(t, counterDeltaKey(beforeMetrics, viewmetrics.Read(), viewmetrics.GenerationRetireRefusedTotal+"{reason="+viewmetrics.RefusedBased+"}"))

			// Re-seed C2 over C1 and test TTL + beforeApply resurrection of C2 skipping C1.
			isolateRetainedBudgetEnv(t, "10m", "0", "0")
			c2b, c2bKey := f.publishLayer("B", CommitLayerGenerationKind, commitLayerID("B"), c1, "unrouted-c2b", 500)
			coB.retainCommit(ctx, c2bKey, c2b)
			clock = clock.Add(20 * time.Minute)
			l.retainedSweep.mu.Lock()
			l.retainedSweep.beforeApply = func() {
				// Touch C2b concurrently right before Phase 6 applies evictions.
				coB.retainCommit(ctx, c2bKey, c2b)
			}
			l.retainedSweep.mu.Unlock()
			require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))
			l.retainedSweep.mu.Lock()
			l.retainedSweep.beforeApply = nil
			l.retainedSweep.mu.Unlock()
			require.True(t, coB.holdsRetainedOrRouted(c2b), "touched C2b must survive Phase 6")
			require.True(t, coA.holdsRetainedOrRouted(c1), "parent C1 must be skipped when child C2b resurrects in Phase 6")
		})

		// (c) Active child commit C3 borrows through an uncached intermediate C2
		// to an older retained commit C1 in Checkout A: C1 stays protected while
		// uncached C2 is not marked as cached/alive.
		t.Run("active_child_commit_protects_borrowed_parent_through_uncached_intermediate", func(t *testing.T) {
			t.Run("sweep_no_eviction_or_refused_based", func(t *testing.T) {
				isolateRetainedBudgetEnv(t, "10m", "1", "0")
				clock := time.Date(2026, 6, 1, 19, 0, 0, 0, time.UTC)
				nowFn := func() time.Time { return clock }
				f := newRetainedBudgetFixture(t, clock)
				l, gate := f.newGatedLifecycle(nowFn)
				coA := f.newCoordinator("A", gate, nowFn)
				coB := f.newCoordinator("B", gate, nowFn)
				l.coordinators["A"] = coA
				l.coordinators["B"] = coB

				cAActive, cAActiveKey := f.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "mid-a-active", 0)
				c1, c1Key := f.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "mid-c1", 0)
				// C2 sits on C1 and is absent from every registered coordinator's reuse cache;
				// an inactive/unregistered checkout route on "M" keeps C2 itself out of unrouted discovery.
				c2, _ := f.publishLayer("M", CommitLayerGenerationKind, commitLayerID("M"), c1, "mid-c2-uncached", 0)
				c3, c3Key := f.publishLayer("B", CommitLayerGenerationKind, commitLayerID("B"), c2, "mid-c3-active", 0)
				f.setRoute("A", cAActive, 0, store_sqlite.RouteActive)
				f.setRoute("M", c2, 0, store_sqlite.RouteActive)
				f.setRoute("B", c3, 0, store_sqlite.RouteActive)

				coA.retainCommit(ctx, c1Key, c1)
				coA.retainCommit(ctx, cAActiveKey, cAActive)
				coA.rememberRoutedCommit(cAActive)
				coB.retainCommit(ctx, c3Key, c3)
				coB.rememberRoutedCommit(c3)

				beforeMetrics := viewmetrics.Read()
				clock = clock.Add(30 * time.Minute)
				retired, pending, err := l.SweepDeferredRetirements(ctx)
				require.NoError(t, err)
				require.Zero(t, retired)
				require.False(t, pending)
				require.True(t, coA.holdsRetainedOrRouted(c1), "borrowed ancestor C1 must stay protected through uncached intermediate C2")
				require.False(t, coA.holdsRetainedOrRouted(c2), "uncached intermediate C2 must remain absent from A reuse cache")
				require.False(t, coB.holdsRetainedOrRouted(c2), "uncached intermediate C2 must remain absent from B reuse cache")
				l.coordMu.Lock()
				require.NotContains(t, l.owed, c1, "borrowed ancestor C1 must not be submitted for retirement")
				l.coordMu.Unlock()
				require.Zero(t, l.retirementParkedCount())
				require.Zero(t, counterDeltaKey(beforeMetrics, viewmetrics.Read(), viewmetrics.GenerationRetireRefusedTotal+"{reason="+viewmetrics.RefusedBased+"}"))
				requireCatalogGenerationPresent(t, f.store, c1)
				requireCatalogGenerationPresent(t, f.store, c2)
				requireCatalogGenerationPresent(t, f.store, c3)
			})

			t.Run("uncached_intermediate_walked_without_marking_it_alive", func(t *testing.T) {
				isolateRetainedBudgetEnv(t, "10m", "1", "0")
				clock := time.Date(2026, 6, 1, 19, 30, 0, 0, time.UTC)
				nowFn := func() time.Time { return clock }
				f := newRetainedBudgetFixture(t, clock)
				l, gate := f.newGatedLifecycle(nowFn)
				coA := f.newCoordinator("A", gate, nowFn)
				coB := f.newCoordinator("B", gate, nowFn)
				l.coordinators["A"] = coA
				l.coordinators["B"] = coB

				cAActive, cAActiveKey := f.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "unmk-a-active", 0)
				c1, c1Key := f.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "unmk-c1", 0)
				// Uncached AND unrouted intermediate C2 -> C1, with active C3 -> C2 on B.
				c2, _ := f.publishLayer("B", CommitLayerGenerationKind, commitLayerID("B"), c1, "unmk-c2-uncached", 0)
				c3, c3Key := f.publishLayer("B", CommitLayerGenerationKind, commitLayerID("B"), c2, "unmk-c3-active", 0)
				// Fresh unrouted dirty layer on A rooted on uncached C2: must still be treated
				// as orphaned on A because uncached C2 is traversed without marking it alive.
				dOnMid, dOnMidKey := f.publishLayer("A", DirtyLayerGenerationKind, dirtyLayerID("A"), c2, "unmk-d-on-c2", 0)
				f.setRoute("A", cAActive, 0, store_sqlite.RouteActive)
				f.setRoute("B", c3, 0, store_sqlite.RouteActive)

				coA.retainCommit(ctx, c1Key, c1)
				coA.retainCommit(ctx, cAActiveKey, cAActive)
				coA.rememberRoutedCommit(cAActive)
				coB.retainCommit(ctx, c3Key, c3)
				coB.rememberRoutedCommit(c3)

				clock = clock.Add(25 * time.Minute)
				coA.retainDirty(ctx, dOnMidKey, dOnMid)
				clock = clock.Add(5 * time.Minute) // T+30m: C1 expired; dOnMid fresh (5m old) but rooted on uncached C2.

				require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))
				require.True(t, coA.holdsRetainedOrRouted(c1), "cached ancestor C1 must stay protected through uncached unrouted C2")
				require.False(t, coA.holdsRetainedOrRouted(dOnMid), "dirty entry rooted on uncached C2 must evict as orphaned because C2 is not marked alive")
				l.coordMu.Lock()
				require.NotContains(t, l.owed, c1, "protected ancestor C1 must not be owed for retirement")
				require.Contains(t, l.owed, dOnMid, "orphaned dirty entry over uncached C2 must be owed")
				l.coordMu.Unlock()
			})
		})

		// (d) Unrouted C3 -> C2 (uncached) -> C1: gap-collapsing preserves TTL protection,
		// leaf-first budget eviction, and Phase 6 resurrection across the uncached intermediate.
		t.Run("unrouted_child_commit_through_uncached_intermediate_orders_and_resurrects", func(t *testing.T) {
			isolateRetainedBudgetEnv(t, "10m", "0", "0")
			clock := time.Date(2026, 6, 1, 20, 0, 0, 0, time.UTC)
			nowFn := func() time.Time { return clock }
			f := newRetainedBudgetFixture(t, clock)
			l, gate := f.newGatedLifecycle(nowFn)
			coA := f.newCoordinator("A", gate, nowFn)
			coB := f.newCoordinator("B", gate, nowFn)
			l.coordinators["A"] = coA
			l.coordinators["B"] = coB

			f.ensureRowCounters()
			c1, c1Key := f.publishLayerWithRows("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "ugap-c1", 500, 2)
			c2, _ := f.publishLayerWithRows("B", CommitLayerGenerationKind, commitLayerID("B"), c1, "ugap-c2-uncached", 500, 2)
			c3, c3Key := f.publishLayerWithRows("B", CommitLayerGenerationKind, commitLayerID("B"), c2, "ugap-c3", 500, 2)

			coA.retainCommit(ctx, c1Key, c1)
			clock = clock.Add(8 * time.Minute)
			coB.retainCommit(ctx, c3Key, c3)

			// At T+12m: C1 is past 10m TTL, C3 is fresh (4m old). Gap-collapsing links
			// C1 -> C3 across uncached C2 so neither is evicted.
			clock = clock.Add(4 * time.Minute)
			require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))
			require.True(t, coA.holdsRetainedOrRouted(c1), "expired C1 must stay protected under fresh descendant C3 across uncached C2")
			require.True(t, coB.holdsRetainedOrRouted(c3))

			// Only the cached parent fits after releasing the leaf and its uncached base.
			isolateRetainedBudgetEnv(t, "0", "1", fmt.Sprint(f.indexedBytes(c1)))
			require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))
			require.False(t, coB.holdsRetainedOrRouted(c3), "leaf C3 must evict before ancestor C1 across uncached C2")
			require.True(t, coA.holdsRetainedOrRouted(c1), "ancestor C1 must remain after leaf C3 satisfies budget")
			l.coordMu.Lock()
			require.NotContains(t, l.owed, c1)
			require.Contains(t, l.owed, c3)
			l.coordMu.Unlock()

			// Re-retain C3 and verify TTL + beforeApply resurrection of C3 skips C1 across uncached C2.
			isolateRetainedBudgetEnv(t, "10m", "0", "0")
			coB.retainCommit(ctx, c3Key, c3)
			clock = clock.Add(20 * time.Minute)
			l.retainedSweep.mu.Lock()
			l.retainedSweep.beforeApply = func() {
				coB.retainCommit(ctx, c3Key, c3)
			}
			l.retainedSweep.mu.Unlock()
			require.True(t, l.evictRetainedCoordinatorLayers(ctx, l.registeredCoordinators()))
			l.retainedSweep.mu.Lock()
			l.retainedSweep.beforeApply = nil
			l.retainedSweep.mu.Unlock()
			require.True(t, coB.holdsRetainedOrRouted(c3), "touched C3 must survive Phase 6")
			require.True(t, coA.holdsRetainedOrRouted(c1), "ancestor C1 must be skipped when descendant C3 resurrects across uncached C2")
		})
	})
}

func TestRetainedBudgetEnvParsing(t *testing.T) {
	t.Run("ttl", func(t *testing.T) {
		cases := []struct {
			raw  string
			want time.Duration
		}{
			{"", defaultRetainedLayerTTL},
			{"5m", 5 * time.Minute},
			{"250ms", 250 * time.Millisecond},
			{"0", 0},
			{"0s", 0},
			{"off", 0},
			{"OFF", 0},
			{"-5m", defaultRetainedLayerTTL},
			{"not-a-duration", defaultRetainedLayerTTL},
		}
		for _, tc := range cases {
			t.Setenv("GORTEX_RETAINED_LAYER_TTL", tc.raw)
			require.Equal(t, tc.want, retainedLayerTTL(), "raw=%q", tc.raw)
		}
	})

	t.Run("max_layers", func(t *testing.T) {
		cases := []struct {
			raw  string
			want int
		}{
			{"", defaultMaxRetainedLayers},
			{"12", 12},
			{"0", 0},
			{"off", 0},
			{"OFF", 0},
			{"-3", defaultMaxRetainedLayers},
			{"garbage", defaultMaxRetainedLayers},
		}
		for _, tc := range cases {
			t.Setenv("GORTEX_RETAINED_LAYERS_MAX", tc.raw)
			require.Equal(t, tc.want, maxRetainedLayers(), "raw=%q", tc.raw)
		}
	})

	t.Run("max_bytes", func(t *testing.T) {
		cases := []struct {
			raw  string
			want int64
		}{
			{"", 2 << 30},
			{"268435456", 256 << 20},
			{"1048576", 1048576},
			{"0", 0},
			{"off", 0},
			{"OFF", 0},
			{"-100", defaultMaxRetainedLayerBytes},
			{"bad", defaultMaxRetainedLayerBytes},
		}
		for _, tc := range cases {
			t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", tc.raw)
			require.Equal(t, tc.want, maxRetainedLayerBytes(), "raw=%q", tc.raw)
		}
	})
}

func TestRetainedEvictionTOCTOUGuardAndResurrectionPropagation(t *testing.T) {
	isolateRetainedBudgetEnv(t, "10m", "0", "0")
	ctx := t.Context()

	t.Run("fixed_clock_seq_and_promotion_guards", func(t *testing.T) {
		fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		fixedClock := func() time.Time { return fixed }
		f := newRetainedBudgetFixture(t, fixed)
		c := f.newCoordinator("co-toctou", nil, fixedClock)

		c1, c1Key := f.publishLayer("co-toctou", CommitLayerGenerationKind, commitLayerID("co-toctou"), 0, "t-c1", 0)
		d1, d1Key := f.publishLayer("co-toctou", DirtyLayerGenerationKind, dirtyLayerID("co-toctou"), c1, "t-d1", 0)

		c.retainCommit(ctx, c1Key, c1)
		c.retainDirty(ctx, d1Key, d1)

		c.mu.Lock()
		c1Seq := c.retainedMeta[c1].seq
		d1Seq := c.retainedMeta[d1].seq
		c.mu.Unlock()

		// Touch via cachedCommit under identical fixed clock bumps seq -> evictRetainedEntry refuses old snapSeq.
		gotC, ok := c.cachedCommit(ctx, c1Key)
		require.True(t, ok)
		require.Equal(t, c1, gotC)
		require.False(t, c.evictRetainedEntry(c1, false, c1Seq), "cachedCommit touch must bump seq even with fixed clock")

		// Touch via cachedDirty under identical fixed clock bumps seq -> evictRetainedEntry refuses old snapSeq.
		gotD, ok := c.cachedDirty(ctx, d1Key)
		require.True(t, ok)
		require.Equal(t, d1, gotD)
		require.False(t, c.evictRetainedEntry(d1, true, d1Seq), "cachedDirty touch must bump seq even with fixed clock")

		// Touch via retainCommit / retainDirty bumps seq.
		c.mu.Lock()
		c1Seq = c.retainedMeta[c1].seq
		d1Seq = c.retainedMeta[d1].seq
		c.mu.Unlock()
		c.retainCommit(ctx, c1Key, c1)
		c.retainDirty(ctx, d1Key, d1)
		require.False(t, c.evictRetainedEntry(c1, false, c1Seq))
		require.False(t, c.evictRetainedEntry(d1, true, d1Seq))

		// Promoted to routedCommit / routedDirty / preferred -> evictRetainedEntry refuses even with matching seq.
		c.rememberRoutedCommit(c1)
		c.mu.Lock()
		c1Seq = c.retainedMeta[c1].seq
		c.mu.Unlock()
		require.False(t, c.evictRetainedEntry(c1, false, c1Seq), "routedCommit must refuse eviction")
		c.rememberRoutedCommit(0)

		c.rememberRoutedDirty(d1)
		c.mu.Lock()
		d1Seq = c.retainedMeta[d1].seq
		c.mu.Unlock()
		require.False(t, c.evictRetainedEntry(d1, true, d1Seq), "routedDirty must refuse eviction")
		c.rememberRoutedDirty(0)

		c.setPreferredDirtyParent(d1, "test")
		require.False(t, c.evictRetainedEntry(d1, true, d1Seq), "preferred dirty parent must refuse eviction")
		c.clearPreferredDirtyParentIf(d1)

		// Matching seq and unrouted/unpreferred succeeds cleanly.
		require.True(t, c.evictRetainedEntry(d1, true, d1Seq))
		require.True(t, c.evictRetainedEntry(c1, false, c1Seq))
	})

	t.Run("cached_lookup_post_read_eviction_returns_miss", func(t *testing.T) {
		fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		f := newRetainedBudgetFixture(t, fixed)
		c1, c1Key := f.publishLayer("co-miss", CommitLayerGenerationKind, commitLayerID("co-miss"), 0, "miss-c1", 0)
		d1, d1Key := f.publishLayer("co-miss", DirtyLayerGenerationKind, dirtyLayerID("co-miss"), c1, "miss-d1", 0)

		var c *CheckoutCoordinator
		callCount := 0
		var seqAfterFirstLock uint64
		c = f.newCoordinator("co-miss", nil, func() time.Time {
			callCount++
			if callCount == 2 {
				// Second c.clock() call runs right after GetViewGeneration and before
				// the post-read lock in cachedCommit/cachedDirty. Verify seq was
				// already bumped under the first lock, then drop the entry.
				c.mu.Lock()
				if meta, ok := c.retainedMeta[c1]; ok {
					seqAfterFirstLock = meta.seq
				}
				c.retained = nil
				c.mu.Unlock()
			}
			return fixed
		})
		c.retainCommit(ctx, c1Key, c1)
		c.mu.Lock()
		seqBefore := c.retainedMeta[c1].seq
		c.mu.Unlock()

		callCount = 0
		got, ok := c.cachedCommit(ctx, c1Key)
		require.False(t, ok, "entry removed before post-GetViewGeneration check must return miss")
		require.Zero(t, got)
		require.Greater(t, seqAfterFirstLock, seqBefore, "cachedCommit must touch seq under first c.mu lock")

		// Same check for cachedDirty.
		c2 := f.newCoordinator("co-miss", nil, func() time.Time { return fixed })
		c2.retainDirty(ctx, d1Key, d1)
		c2.mu.Lock()
		dSeqBefore := c2.retainedMeta[d1].seq
		c2.mu.Unlock()
		dCalls := 0
		var dSeqAfterFirst uint64
		c2.now = func() time.Time {
			dCalls++
			if dCalls == 2 {
				c2.mu.Lock()
				if meta, ok := c2.retainedMeta[d1]; ok {
					dSeqAfterFirst = meta.seq
				}
				c2.retainedDirty = nil
				c2.mu.Unlock()
			}
			return fixed
		}
		gotD, ok := c2.cachedDirty(ctx, d1Key)
		require.False(t, ok, "dirty entry removed before post-GetViewGeneration check must return miss")
		require.Zero(t, gotD)
		require.Greater(t, dSeqAfterFirst, dSeqBefore, "cachedDirty must touch seq under first c.mu lock")
	})

	t.Run("phase6_resurrection_same_coordinator_and_cross_coordinator", func(t *testing.T) {
		// (a) Same-coordinator chain D2 -> D1 -> C1: beforeApply touches D2 -> D1 and C1 skipped.
		t.Run("same_coordinator_chain", func(t *testing.T) {
			isolateRetainedBudgetEnv(t, "10m", "0", "0")
			clock := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
			nowFn := func() time.Time { return clock }
			f := newRetainedBudgetFixture(t, clock)
			l, gate := f.newGatedLifecycle(nowFn)
			c := f.newCoordinator("co-res", gate, nowFn)
			l.coordinators["co-res"] = c

			c1, c1Key := f.publishLayer("co-res", CommitLayerGenerationKind, commitLayerID("co-res"), 0, "res-c1", 0)
			d1, d1Key := f.publishLayer("co-res", DirtyLayerGenerationKind, dirtyLayerID("co-res"), c1, "res-d1", 0)
			d2, d2Key := f.publishLayer("co-res", DirtyLayerGenerationKind, dirtyLayerID("co-res"), d1, "res-d2", 0)

			c.retainCommit(ctx, c1Key, c1)
			c.retainDirty(ctx, d1Key, d1)
			c.retainDirty(ctx, d2Key, d2)

			beforeMetrics := viewmetrics.Read()
			clock = clock.Add(20 * time.Minute)
			l.retainedSweep.mu.Lock()
			l.retainedSweep.beforeApply = func() {
				c.retainDirty(ctx, d2Key, d2)
			}
			l.retainedSweep.mu.Unlock()

			retired, pending, err := l.SweepDeferredRetirements(ctx)
			require.NoError(t, err)
			require.Zero(t, retired)
			require.False(t, pending)
			require.True(t, c.holdsRetainedOrRouted(d2))
			require.True(t, c.holdsRetainedOrRouted(d1), "D1 must be skipped when D2 resurrects")
			require.True(t, c.holdsRetainedOrRouted(c1), "C1 must be skipped when D2 resurrects")
			require.Zero(t, counterDeltaKey(beforeMetrics, viewmetrics.Read(), viewmetrics.GenerationRetireRefusedTotal+"{reason="+viewmetrics.RefusedBased+"}"))
		})

		// (b) Cross-coordinator shared commit: A holds expired C1, B holds orphaned D_B rooted on C1.
		t.Run("cross_coordinator_shared_commit", func(t *testing.T) {
			isolateRetainedBudgetEnv(t, "10m", "0", "0")
			clock := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
			nowFn := func() time.Time { return clock }
			f := newRetainedBudgetFixture(t, clock)
			l, gate := f.newGatedLifecycle(nowFn)
			coA := f.newCoordinator("A", gate, nowFn)
			coB := f.newCoordinator("B", gate, nowFn)
			l.coordinators["A"] = coA
			l.coordinators["B"] = coB

			c1, c1Key := f.publishLayer("A", CommitLayerGenerationKind, commitLayerID("A"), 0, "xres-c1", 0)
			dB, dBKey := f.publishLayer("B", DirtyLayerGenerationKind, dirtyLayerID("B"), c1, "xres-db", 0)

			coA.retainCommit(ctx, c1Key, c1)
			coB.retainDirty(ctx, dBKey, dB)

			clock = clock.Add(20 * time.Minute)
			// Test both coordinator slice orders [A, B] and [B, A] to prove map/slice
			// iteration order can never evict (A, C1) before (B, D_B).
			for _, order := range [][]*CheckoutCoordinator{{coA, coB}, {coB, coA}} {
				l.retainedSweep.mu.Lock()
				l.retainedSweep.lastSweep = time.Time{}
				l.retainedSweep.beforeApply = func() {
					coB.retainDirty(ctx, dBKey, dB)
				}
				l.retainedSweep.mu.Unlock()

				require.True(t, l.evictRetainedCoordinatorLayers(ctx, order))
				require.True(t, coB.holdsRetainedOrRouted(dB), "touched D_B must survive")
				require.True(t, coA.holdsRetainedOrRouted(c1), "A's C1 must be skipped when B's D_B resurrects")
			}
		})
	})
}

func TestRetainedEvictionAndRetirementInUseConcurrentRace(t *testing.T) {
	isolateRetainedBudgetEnv(t, "1ms", "2", "0")
	f := newCoordinatorFixture(t)
	ctx := t.Context()

	l := newGenerationRetirementLifecycle(f.store, time.Now())
	l.now = nil // use live wall clock so the 1ms TTL eviction path also runs concurrently under -race
	l.leases = f.leases
	l.coordinators = map[string]*CheckoutCoordinator{}
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)

	// Construct real coordinators via NewCheckoutCoordinator (PollInterval: -1, Logger: zap.NewNop())
	// so Close()/dropCoordinator and c.logger are fully initialized.
	makeRealCoord := func(checkoutID string) *CheckoutCoordinator {
		t.Helper()
		require.NoError(t, f.catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
			CheckoutID:    checkoutID,
			Incarnation:   "inc-" + checkoutID,
			FamilyID:      f.familyID,
			State:         store_sqlite.CheckoutStateReady,
			DesiredMode:   store_sqlite.CheckoutModeAutomatic,
			EffectiveMode: store_sqlite.CheckoutModeAutomatic,
			LastSeen:      time.Now().Unix(),
		}))
		head := builderGit(t, f.worktree, "rev-parse", "HEAD")
		tree := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
		c, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
			CheckoutID:   checkoutID,
			CheckoutRoot: f.worktree,
			FamilyID:     f.familyID,
			HeadCommit:   head,
			HeadTree:     tree,
			RepoPrefix:   builderRepoPrefix,
			Store:        f.store,
			Builder:      builderNewBuilder(f.store),
			Leases:       f.leases,
			Logger:       zap.NewNop(),
			Gate:         gate,
			PollInterval: -1,
			Retain:       4,
			now:          l.clock,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	cMain := makeRealCoord("race-main")
	l.coordinators["race-main"] = cMain

	const dropCount = 4
	dropIDs := make([]string, dropCount)
	dropCoords := make([]*CheckoutCoordinator, dropCount)
	for i := 0; i < dropCount; i++ {
		dropIDs[i] = fmt.Sprintf("race-drop-%d", i)
		dropCoords[i] = makeRealCoord(dropIDs[i])
		l.coordinators[dropIDs[i]] = dropCoords[i]
	}

	// Seed several commit and dirty layers in the real SQLite store.
	var commitIDs []int64
	var commitKeys []string
	var dirtyIDs []int64
	var dirtyKeys []string
	nowUnix := time.Now().Unix()
	for i := 0; i < 6; i++ {
		cid, h, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
			OwnerKind:      checkoutLayerOwnerKind,
			GraphID:        f.graphID,
			CheckoutID:     "race-main",
			LayerID:        commitLayerID("race-main"),
			GenerationKind: CommitLayerGenerationKind,
			TreeOID:        fmt.Sprintf("race-c-tree-%d", i),
			CreatedAt:      nowUnix,
		})
		require.NoError(t, err)
		require.NoError(t, h.Close())
		require.NoError(t, f.store.PublishPayloadGeneration(ctx, cid, nowUnix))
		row, found, err := f.catalog.GetViewGeneration(ctx, cid)
		require.NoError(t, err)
		require.True(t, found)
		commitIDs = append(commitIDs, cid)
		commitKeys = append(commitKeys, generationRowKey(row))

		did, dh, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
			OwnerKind:        checkoutLayerOwnerKind,
			GraphID:          f.graphID,
			CheckoutID:       "race-main",
			LayerID:          dirtyLayerID("race-main"),
			GenerationKind:   DirtyLayerGenerationKind,
			BaseGenerationID: cid,
			TreeOID:          fmt.Sprintf("race-d-tree-%d", i),
			CreatedAt:        nowUnix,
		})
		require.NoError(t, err)
		require.NoError(t, dh.Close())
		require.NoError(t, f.store.PublishPayloadGeneration(ctx, did, nowUnix))
		drow, found, err := f.catalog.GetViewGeneration(ctx, did)
		require.NoError(t, err)
		require.True(t, found)
		dirtyIDs = append(dirtyIDs, did)
		dirtyKeys = append(dirtyKeys, generationRowKey(drow))
	}
	for i, cDrop := range dropCoords {
		cDrop.retainCommit(ctx, commitKeys[i], commitIDs[i])
	}

	const iterations = 40
	start := make(chan struct{})
	var wg sync.WaitGroup

	// Goroutine 1: c.compaction.mu -> c.retainDirty (verifies compaction.mu -> c.mu lock order)
	// alongside setPreferredDirtyParent and takePreferredDirtyParent.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < iterations; i++ {
			idx := i % len(dirtyIDs)
			cMain.compaction.mu.Lock()
			cMain.retainDirty(ctx, dirtyKeys[idx], dirtyIDs[idx])
			cMain.compaction.mu.Unlock()
			cMain.setPreferredDirtyParent(dirtyIDs[idx], "race")
			_ = cMain.takePreferredDirtyParent()
		}
	}()

	// Goroutine 2: retainCommit, retainDirty, cachedCommit, cachedDirty, releaseCommit, releaseDirty.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < iterations; i++ {
			idx := i % len(commitIDs)
			cMain.retainCommit(ctx, commitKeys[idx], commitIDs[idx])
			_, _ = cMain.cachedCommit(ctx, commitKeys[idx])
			cMain.retainDirty(ctx, dirtyKeys[idx], dirtyIDs[idx])
			_, _ = cMain.cachedDirty(ctx, dirtyKeys[idx])
			cMain.releaseCommit(ctx, commitIDs[idx])
			cMain.releaseDirty(ctx, dirtyIDs[idx])
		}
	}()

	// Goroutine 3: SweepDeferredRetirements and retirementInUseContext.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < iterations; i++ {
			_, _, _ = l.SweepDeferredRetirements(ctx)
			idx := i % len(commitIDs)
			_ = cMain.retirementInUseContext(ctx, commitIDs[idx])
			_ = cMain.retirementInUseContext(ctx, dirtyIDs[idx])
		}
	}()

	// Goroutine 4: dropCoordinatorOwnedRetainedDebt handover concurrently with Goroutine 5's dropCoordinator.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < iterations; i++ {
			slot := i % len(dropCoords)
			_ = l.dropCoordinatorOwnedRetainedDebt(ctx, commitIDs[slot], dropCoords[slot], true)
		}
	}()

	// Goroutine 5: dropCoordinator concurrently while Goroutine 4 runs dropCoordinatorOwnedRetainedDebt.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for _, id := range dropIDs {
			runtime.Gosched()
			l.dropCoordinator(id)
		}
	}()

	close(start)
	wg.Wait()
}
