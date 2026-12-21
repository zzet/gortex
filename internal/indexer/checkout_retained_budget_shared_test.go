package indexer

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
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
