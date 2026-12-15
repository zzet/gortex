package indexer

import (
	"database/sql"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Malformed ancestry and negative counters cannot be written through the
// catalog. Exclude the store's writer while changing one fixture row.
func execRetainedTestSQL(t testing.TB, store *store_sqlite.Store, query string, args ...any) {
	t.Helper()
	release, err := store.HoldWriteGate(t.Context())
	require.NoError(t, err)
	defer release()
	db, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), "PRAGMA busy_timeout = 5000")
	require.NoError(t, err)
	result, err := db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
}

type costFixture struct {
	t     *testing.T
	store *store_sqlite.Store
	cat   *store_sqlite.Catalog
	ref   RetainedCostScope
}

func newCostFixture(t *testing.T) *costFixture {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	t.Setenv("GORTEX_SQLITE_ROW_COUNTERS", "1")
	s := builderOpenStore(t, "cost")
	return &costFixture{t, s, s.Catalog(), RetainedCostScope{OwnerKind: refViewOwnerKind, GraphID: "graph"}}
}

func (f *costFixture) publish(owner, graphID, kind string, parent int64, count int) int64 {
	t := f.t
	t.Helper()
	id, h, err := f.store.BeginPayloadGeneration(t.Context(), store_sqlite.PayloadGenerationRequest{
		OwnerKind: owner, GraphID: graphID, GenerationKind: kind, BaseGenerationID: parent, CreatedAt: 1,
	})
	require.NoError(t, err)
	nodes := make([]*graph.Node, count)
	for i := range nodes {
		name := fmt.Sprintf("Fn%d", i)
		nodes[i] = &graph.Node{ID: "repo/file.go::" + name, Kind: graph.KindFunction, Name: name, FilePath: "repo/file.go", RepoPrefix: "repo"}
	}
	require.NoError(t, h.AddBatchChecked(nodes, nil))
	require.NoError(t, h.SetFileMetas("repo", []graph.FileMetaRow{{FilePath: "repo/file.go", ContentHash: "hash", Size: 100, NodeCount: count}}))
	require.NoError(t, h.Close())
	require.NoError(t, f.store.PublishPayloadGeneration(t.Context(), id, 2))
	return id
}

func (f *costFixture) tip(parent int64, count int) int64 {
	f.t.Helper()
	return f.publish(f.ref.OwnerKind, f.ref.GraphID, CommitLayerGenerationKind, parent, count)
}

func (f *costFixture) project(req RetainedCostProjectionRequest) RetainedCostProjection {
	f.t.Helper()
	p, err := ProjectRetainedCost(f.t.Context(), f.cat, req)
	require.NoError(f.t, err)
	return p
}

func TestProjectRetainedCostSharedParentAndFinalConsumerRelease(t *testing.T) {
	f := newCostFixture(t)
	base := f.publish(checkoutLayerOwnerKind, f.ref.GraphID, DedicatedBaseGenerationKind, 0, 50)
	parent := f.tip(base, 6)
	first, second := f.tip(parent, 2), f.tip(parent, 3)
	require.NoError(t, f.store.EnsureRowCounters(t.Context()))
	batch, err := f.cat.GenerationPayloadCosts(t.Context(), []int64{parent, first, second})
	require.NoError(t, err)
	price := func(id int64) int64 { return batch.Costs[id].IndexedBytesEstimate }
	req := RetainedCostProjectionRequest{Scope: f.ref, CurrentRoots: []int64{first, second, first}, HasSurvivingRoots: true, SurvivingRoots: []int64{second}}
	p := f.project(req)
	require.Equal(t, RetainedCostSummary{Generations: 3, KnownGenerations: 3, SourceBytes: 300, Accounting: store_sqlite.PayloadCostKnown,
		IndexedBytesEstimate: price(parent) + price(first) + price(second)}, p.Current)
	require.Equal(t, []int64{first}, p.ReleasedIDs)
	require.Equal(t, price(first), p.Released.IndexedBytesEstimate)

	// A second selector still references the very same physical tip.
	req.CurrentRoots = []int64{second}
	p = f.project(req)
	require.Empty(t, p.ReleasedIDs)
	require.Zero(t, p.Released.Generations)
	req.SurvivingRoots = nil
	p = f.project(req)
	require.Equal(t, []int64{parent, second}, p.ReleasedIDs)
	require.Equal(t, price(parent)+price(second), p.Released.IndexedBytesEstimate)
}

func TestProjectRetainedCostMarginalParentPin(t *testing.T) {
	f := newCostFixture(t)
	parent := f.tip(0, 5)
	tip, other := f.tip(parent, 1), f.tip(0, 8)
	require.NoError(t, f.store.EnsureRowCounters(t.Context()))
	req := RetainedCostProjectionRequest{Scope: f.ref, CurrentRoots: []int64{tip}, PinRoots: []int64{parent}}
	p, err := ProjectRetainedCost(nil, f.cat, req)
	require.NoError(t, err)
	require.Equal(t, p.Current, p.Projected)
	require.Nil(t, p.NewlyPinnedIDs)
	require.Zero(t, p.Marginal.Generations)
	req.PinRoots = []int64{other, parent, other}
	p = f.project(req)
	require.Equal(t, []int64{other}, p.NewlyPinnedIDs)
	require.Equal(t, store_sqlite.EstimateIndexedPayloadBytes(8, 0), p.Marginal.IndexedBytesEstimate)
	capBytes := p.Current.IndexedBytesEstimate + p.Marginal.IndexedBytesEstimate
	require.True(t, p.FitsProjectedBudget(capBytes))
	require.True(t, p.FitsProjectedBudget(0))
	require.False(t, p.FitsProjectedBudget(capBytes-1))
	execRetainedTestSQL(t, f.store, "UPDATE generation_row_counts SET nodes=? WHERE view_gen=?", int64(math.MaxInt64), other)
	p = f.project(req)
	require.Equal(t, int64(math.MaxInt64), p.Projected.IndexedBytesEstimate)
	require.False(t, p.FitsProjectedBudget(capBytes))
}

func TestProjectRetainedCostRejectsCyclicTooDeepAndIncomplete(t *testing.T) {
	f := newCostFixture(t)
	req := RetainedCostProjectionRequest{Scope: f.ref}
	check := func(id int64, want error) {
		t.Helper()
		_, err := ProjectRetainedCost(t.Context(), f.cat, RetainedCostProjectionRequest{
			Scope: req.Scope, PinRoots: []int64{id},
		})
		require.ErrorIs(t, err, want)
	}
	check(0, store_sqlite.ErrCatalogInvalidValue)
	check(-1, store_sqlite.ErrCatalogInvalidValue)
	check(math.MaxInt64, ErrRetainedAncestryIncomplete)
	base := f.publish(checkoutLayerOwnerKind, f.ref.GraphID, DedicatedBaseGenerationKind, 0, 1)
	one := f.tip(base, 1)
	three := f.tip(f.tip(one, 1), 1)
	req.Scope.MaxDepth = 3
	req.CurrentRoots = []int64{three}
	require.Equal(t, 3, f.project(req).Current.Generations)
	req.CurrentRoots = nil
	check(f.tip(three, 1), ErrRetainedAncestryTooDeep)
	const reparent = "UPDATE view_generations SET base_generation_id=? WHERE generation_id=?"
	execRetainedTestSQL(t, f.store, reparent, three, one)
	check(three, ErrRetainedAncestryCyclic)
	execRetainedTestSQL(t, f.store, reparent, int64(math.MaxInt64), one)
	check(three, ErrRetainedAncestryIncomplete)

	req.Scope = RetainedCostScope{OwnerKind: checkoutLayerOwnerKind}
	id := f.publish(checkoutLayerOwnerKind, f.ref.GraphID, CommitLayerGenerationKind, base, 1)
	for range maxChainWalkDepth {
		id = f.publish(checkoutLayerOwnerKind, f.ref.GraphID, DirtyLayerGenerationKind, id, 1)
	}
	req.PinRoots = []int64{id}
	require.Equal(t, maxChainWalkDepth+1, f.project(req).Marginal.Generations)
	check(f.publish(checkoutLayerOwnerKind, f.ref.GraphID, DirtyLayerGenerationKind, id, 1), ErrRetainedAncestryTooDeep)
}

func TestProjectRetainedCostUnknownAndPartialAccounting(t *testing.T) {
	f := newCostFixture(t)
	parent := f.tip(0, 2)
	tip := f.tip(parent, 3)
	req := RetainedCostProjectionRequest{Scope: f.ref, PinRoots: []int64{tip}}
	require.False(t, f.store.RowCountersReady())
	p := f.project(req)
	require.Equal(t, store_sqlite.PayloadCostUnknown, p.Projected.Accounting)
	require.Equal(t, 2, p.Projected.UnknownGenerations)
	require.Equal(t, int64(200), p.Projected.SourceBytes)
	require.False(t, p.FitsProjectedBudget(0))
	require.NoError(t, f.store.EnsureRowCounters(t.Context()))
	execRetainedTestSQL(t, f.store, "UPDATE generation_row_counts SET nodes=-1 WHERE view_gen=?", parent)
	p = f.project(req)
	require.Equal(t, store_sqlite.PayloadCostPartial, p.Projected.Accounting)
	require.Equal(t, 1, p.Projected.UnknownGenerations)
	require.Equal(t, store_sqlite.EstimateIndexedPayloadBytes(3, 0), p.Projected.IndexedBytesEstimate)
	require.False(t, p.FitsProjectedBudget(math.MaxInt64))
}

func TestProjectRetainedCostCrossGraphAndCheckoutScopeBoundaries(t *testing.T) {
	f := newCostFixture(t)
	foreign := f.publish(refViewOwnerKind, "other", CommitLayerGenerationKind, 0, 10)
	local := f.tip(foreign, 1)
	base := f.publish(checkoutLayerOwnerKind, f.ref.GraphID, DedicatedBaseGenerationKind, 0, 50)
	commit := f.publish(checkoutLayerOwnerKind, f.ref.GraphID, CommitLayerGenerationKind, base, 2)
	dirty := f.publish(checkoutLayerOwnerKind, f.ref.GraphID, DirtyLayerGenerationKind, commit, 3)
	require.NoError(t, f.store.EnsureRowCounters(t.Context()))
	req := RetainedCostProjectionRequest{Scope: f.ref, PinRoots: []int64{local, dirty, base}}
	require.Equal(t, []int64{local}, f.project(req).NewlyPinnedIDs)
	req.Scope = RetainedCostScope{OwnerKind: checkoutLayerOwnerKind}
	p := f.project(req)
	require.Equal(t, []int64{commit, dirty}, p.NewlyPinnedIDs)
	require.Equal(t, store_sqlite.EstimateIndexedPayloadBytes(5, 0), p.Projected.IndexedBytesEstimate)
}
