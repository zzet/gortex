package indexer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

const retentionGraphID = "graph-retention"

type retentionFixture struct {
	t         testing.TB
	lifecycle *CheckoutLifecycle
	store     *store_sqlite.Store
	catalog   *store_sqlite.Catalog
	now       time.Time
}

func newRetentionFixture(t testing.TB, bounds RefViewRetention) *retentionFixture {
	t.Helper()
	store := builderOpenStore(t, "retention")
	now := time.Unix(1_000_000_000, 0)
	f := &retentionFixture{
		t:       t,
		store:   store,
		catalog: store.Catalog(),
		now:     now,
	}
	f.lifecycle = &CheckoutLifecycle{
		store:            store,
		catalog:          store.Catalog(),
		leases:           graphview.NewLeaseManager(),
		logger:           zap.NewNop(),
		now:              func() time.Time { return f.now },
		refViewRetention: bounds.withDefaults(),
	}
	return f
}

func (f *retentionFixture) ensureRowCounters() {
	f.t.Helper()
	f.t.Setenv("GORTEX_SQLITE_ROW_COUNTERS", "1")
	require.NoError(f.t, f.store.EnsureRowCounters(context.Background()))
	require.True(f.t, f.store.RowCountersReady())
}

func (f *retentionFixture) publishGeneration(layerID string) int64 {
	f.t.Helper()
	return f.publishGenerationInGraph(retentionGraphID, layerID)
}

func (f *retentionFixture) publishGenerationInGraph(graphID, layerID string) int64 {
	f.t.Helper()
	return f.publishLayer(graphID, layerID, CommitLayerGenerationKind, 0, 1)
}

func (f *retentionFixture) publishLayer(graphID, layerID, kind string, base int64, count int) int64 {
	f.t.Helper()
	ctx := context.Background()
	owner := refViewOwnerKind
	if kind == DedicatedBaseGenerationKind {
		owner = checkoutLayerOwnerKind
	}
	generationID, handle, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind:        owner,
		GraphID:          graphID,
		LayerID:          layerID,
		GenerationKind:   kind,
		BaseGenerationID: base,
		TreeOID:          "tree-" + layerID,
		CreatedAt:        f.now.Unix(),
	})
	if err != nil {
		f.t.Fatalf("BeginPayloadGeneration(%s): %v", layerID, err)
	}
	path := layerID + "/file.go"
	nodes := []*graph.Node{{ID: path, Kind: graph.KindFile, Name: "file.go",
		FilePath: path, RepoPrefix: builderRepoPrefix, Language: "go"}}
	var edges []*graph.Edge
	for i := 1; i < count; i++ {
		name := fmt.Sprintf("F%d", i)
		id := path + "::" + name
		nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, Name: name,
			FilePath: path, RepoPrefix: builderRepoPrefix, Language: "go"})
		edges = append(edges, &graph.Edge{From: path, To: id, Kind: graph.EdgeCalls, FilePath: path})
	}
	handle.AddBatch(nodes, edges)
	// Same source size, independent of the indexed payload.
	if err := handle.SetFileMetas(builderRepoPrefix, []graph.FileMetaRow{{
		FilePath: path, ContentHash: "hash-" + layerID, Size: 1024, NodeCount: count,
	}}); err != nil {
		f.t.Fatalf("SetFileMetas(%s): %v", layerID, err)
	}
	if err := f.store.PublishPayloadGeneration(ctx, generationID, f.now.Unix()); err != nil {
		f.t.Fatalf("PublishPayloadGeneration(%s): %v", layerID, err)
	}
	return generationID
}

// beginGeneration writes one ref-view generation and leaves it in the building
// state — what a build in flight looks like to the sweep, and what a build
// whose process died leaves behind.
func (f *retentionFixture) beginGeneration(layerID string, createdAt time.Time) int64 {
	f.t.Helper()
	generationID, _, err := f.store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
		OwnerKind:      refViewOwnerKind,
		GraphID:        retentionGraphID,
		LayerID:        layerID,
		GenerationKind: CommitLayerGenerationKind,
		TreeOID:        "tree-" + layerID,
		CreatedAt:      createdAt.Unix(),
	})
	if err != nil {
		f.t.Fatalf("BeginPayloadGeneration(%s): %v", layerID, err)
	}
	return generationID
}

// Failed payloads compete on count and indexed cost. Ready payloads with no
// selector are recovered first, independently of those limits.
func (f *retentionFixture) failedGeneration(layer string) int64 {
	f.t.Helper()
	return f.markFailed(f.publishGeneration(layer))
}

// Keep the real payload, source bytes and row counters for pricing tests.
func (f *retentionFixture) markFailed(id int64) int64 {
	f.t.Helper()
	require.NoError(f.t, f.catalog.SetViewGenerationState(f.t.Context(), id, store_sqlite.ViewGenerationFailed, store_sqlite.ViewGenerationReady))
	return id
}

func (f *retentionFixture) costs(ids ...int64) map[int64]store_sqlite.GenerationPayloadCost {
	f.t.Helper()
	batch, err := f.catalog.GenerationPayloadCosts(context.Background(), ids)
	require.NoError(f.t, err)
	require.Zero(f.t, batch.Missing)
	require.Equal(f.t, store_sqlite.PayloadCostKnown, batch.Accounting)
	return batch.Costs
}

func (f *retentionFixture) graphBytes() int64 {
	f.t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{
		GraphID: retentionGraphID, OwnerKind: refViewOwnerKind,
	})
	require.NoError(f.t, err)
	ids := make([]int64, len(rows))
	for i := range rows {
		ids[i] = rows[i].GenerationID
	}
	var total int64
	for _, c := range f.costs(ids...) {
		total += c.IndexedBytesEstimate
	}
	return total
}

// serve points a ref view at a generation with a given last-selection time.
func (f *retentionFixture) serve(refViewID string, generationID int64, selected time.Time) {
	f.t.Helper()
	f.serveInGraph(retentionGraphID, refViewID, generationID, selected)
}

func (f *retentionFixture) serveInGraph(graphID, refViewID string, generationID int64, selected time.Time) {
	f.t.Helper()
	f.serveInGraphAtEpoch(graphID, refViewID, generationID, selected, 0)
}

func (f *retentionFixture) serveInGraphAtEpoch(graphID, refViewID string, generationID int64, selected time.Time, routeEpoch int64) {
	f.t.Helper()
	ctx := context.Background()
	if err := f.catalog.UpsertRefView(ctx, store_sqlite.RefView{
		RefViewID:               refViewID,
		GraphID:                 graphID,
		SelectorKind:            "git_ref",
		SelectorValue:           "refs/heads/" + refViewID,
		EnrichmentProfile:       defaultEnrichmentProfile,
		DesiredTree:             "tree-" + refViewID,
		ActiveGenerationID:      generationID,
		ActiveTree:              "tree-" + refViewID,
		DesiredBuildFingerprint: "fp-" + refViewID,
		ActiveBuildFingerprint:  "fp-" + refViewID,
		RouteEpoch:              routeEpoch,
		State:                   store_sqlite.RefViewReady,
		ExactView:               true,
		LastResolved:            selected.Unix(),
		LastSelected:            selected.Unix(),
	}); err != nil {
		f.t.Fatalf("UpsertRefView(%s): %v", refViewID, err)
	}
}

func (f *retentionFixture) liveGenerations() map[int64]bool {
	f.t.Helper()
	return f.liveGenerationsInGraph(retentionGraphID)
}

func (f *retentionFixture) liveGenerationsInGraph(graphID string) map[int64]bool {
	f.t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{
		GraphID: graphID,
	})
	if err != nil {
		f.t.Fatalf("ListViewGenerations: %v", err)
	}
	out := map[int64]bool{}
	for _, row := range rows {
		out[row.GenerationID] = true
	}
	return out
}

// The deferred worker also collects ready rows whose graph was deleted.
// Keep that independent teardown path out of displacement scenarios.
func (f *retentionFixture) registerGraph(t *testing.T) {
	f.t.Helper()
	identity := refViewFixture{
		t: t, catalog: f.catalog, repo: f.t.TempDir(), graphID: retentionGraphID,
		familyID: "ref-family", checkoutID: "ref-owner", treeA: "tree-base",
	}
	identity.writeCatalogIdentity()
}

func (f *retentionFixture) advanceRef(name string, id int64) store_sqlite.RefViewAdoptionOutcome {
	f.t.Helper()
	out, err := f.catalog.AdoptRefViewGeneration(f.t.Context(), store_sqlite.AdoptRefViewGenerationRequest{
		RefViewID: name, GenerationID: id, LastSelected: f.now.Unix(),
		ExpectedDesiredTree: "tree-" + name, ExpectedDesiredBuildFingerprint: "fp-" + name,
		ActiveTree: "tree-" + name, ActiveBuildFingerprint: "fp-" + name, ExactView: true,
	})
	require.NoError(f.t, err)
	return out
}
