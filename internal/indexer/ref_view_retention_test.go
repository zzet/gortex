//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Retention fixture.
//
// The sweep reads three things — the ref-view generations of a graph, the
// views pointing at them, and its own clock — and offers what the bounds no
// longer keep to the same guarded retire the coordinators use. So the fixture
// writes exactly those rows and drives the pass directly: what a build
// produced is irrelevant to which generation the bounds evict.

const retentionGraphID = "graph-retention"

type retentionFixture struct {
	t         *testing.T
	lifecycle *CheckoutLifecycle
	store     *store_sqlite.Store
	catalog   *store_sqlite.Catalog
	now       time.Time
}

func newRetentionFixture(t *testing.T, bounds RefViewRetention) *retentionFixture {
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

// publishGeneration writes one ready ref-view generation. The publish measures
// and records its payload size itself, which is the size the byte bound reads.
func (f *retentionFixture) publishGeneration(layerID string) int64 {
	f.t.Helper()
	return f.publishGenerationInGraph(retentionGraphID, layerID)
}

func (f *retentionFixture) publishGenerationInGraph(graphID, layerID string) int64 {
	f.t.Helper()
	ctx := context.Background()
	generationID, handle, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind:      refViewOwnerKind,
		GraphID:        graphID,
		LayerID:        layerID,
		GenerationKind: CommitLayerGenerationKind,
		TreeOID:        "tree-" + layerID,
		CreatedAt:      f.now.Unix(),
	})
	if err != nil {
		f.t.Fatalf("BeginPayloadGeneration(%s): %v", layerID, err)
	}
	handle.AddBatch([]*graph.Node{{
		ID: layerID + "/file.go", Kind: graph.KindFile, Name: "file.go",
		FilePath: layerID + "/file.go", RepoPrefix: builderRepoPrefix, Language: "go",
	}}, nil)
	// The publish measures storage_bytes from the generation's file rows, so a
	// fixture that wants the byte bound to see anything has to write them.
	if err := handle.SetFileMetas(builderRepoPrefix, []graph.FileMetaRow{{
		FilePath: layerID + "/file.go", ContentHash: "hash-" + layerID, Size: 1024, NodeCount: 1,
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

// graphBytes sums the payload sizes the publishes recorded.
func (f *retentionFixture) graphBytes() int64 {
	f.t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{
		GraphID: retentionGraphID,
	})
	if err != nil {
		f.t.Fatalf("ListViewGenerations: %v", err)
	}
	var total int64
	for _, row := range rows {
		total += row.StorageBytes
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

// TestRefViewRetentionEvictsLeastRecentlySelected pins the count bound: past
// the per-graph cap the oldest inactive generations go and the newest stay,
// and the generation a recently selected view is serving is never among them
// however far over the cap the graph is.
func TestRefViewRetentionEvictsLeastRecentlySelected(t *testing.T) {
	const limit = 3
	for _, pageSize := range []int{0, 2} {
		t.Run(fmt.Sprintf("pageSize=%d", pageSize), func(t *testing.T) {
			f := newRetentionFixture(t, RefViewRetention{
				RetainInactive:       24 * time.Hour,
				MaxCachedGenerations: limit,
			})
			f.lifecycle.refViewRetentionPageSize = pageSize

			// One view actively serving, selected a moment ago.
			served := f.publishGeneration("served")
			f.serve("served", served, f.now.Add(-time.Minute))

			// limit + 2 generations nothing points at any more — what a graph
			// accumulates as the branches it was asked about move on.
			ids := make([]int64, 0, limit+2)
			for i := range limit + 2 {
				f.now = f.now.Add(time.Minute)
				ids = append(ids, f.publishGeneration(fmt.Sprintf("stranded%d", i)))
			}

			// The graph holds 1 + limit + 2 generations, so three have to go.
			if retired := f.lifecycle.sweepRefViewRetention(context.Background()); retired != 3 {
				t.Fatalf("the sweep retired %d generations, want the 3 over the cap of %d", retired, limit)
			}
			live := f.liveGenerations()
			if !live[served] {
				t.Error("the generation a recently selected view is serving was evicted")
			}
			for i, generationID := range ids {
				want := i >= 3
				if live[generationID] != want {
					t.Errorf("generation %d (publish rank %d) live=%v, want %v",
						generationID, i, live[generationID], want)
				}
			}
		})
	}
}

// TestRefViewRetentionKeepsWhatFitsTheBounds pins the other direction: a graph
// inside every bound loses nothing, however many sweeps run.
func TestRefViewRetentionKeepsWhatFitsTheBounds(t *testing.T) {
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       24 * time.Hour,
		MaxCachedGenerations: 8,
	})
	var ids []int64
	for i := range 3 {
		name := fmt.Sprintf("keep%d", i)
		generationID := f.publishGeneration(name)
		f.serve(name, generationID, f.now.Add(-time.Minute))
		ids = append(ids, generationID)
	}
	for range 2 {
		if retired := f.lifecycle.sweepRefViewRetention(context.Background()); retired != 0 {
			t.Fatalf("a sweep inside every bound retired %d generations", retired)
		}
	}
	live := f.liveGenerations()
	for _, generationID := range ids {
		if !live[generationID] {
			t.Errorf("generation %d went while it was inside every bound", generationID)
		}
	}
}

// TestRefViewRetentionEvictsPastTheWindow pins the recency bound: a view that
// nobody has selected for longer than the window loses its payload even when
// the count and byte bounds have room.
func TestRefViewRetentionEvictsPastTheWindow(t *testing.T) {
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 100,
	})
	fresh := f.publishGeneration("fresh")
	f.serve("fresh", fresh, f.now.Add(-time.Minute))
	stale := f.publishGeneration("stale")
	f.serve("stale", stale, f.now.Add(-8*time.Hour))

	if retired := f.lifecycle.sweepRefViewRetention(context.Background()); retired != 1 {
		t.Fatalf("the sweep retired %d generations, want the one past the window", retired)
	}
	live := f.liveGenerations()
	if !live[fresh] {
		t.Error("the recently selected view lost its generation")
	}
	if live[stale] {
		t.Error("the view nobody has selected for eight hours kept its generation")
	}
	if _, found, err := f.catalog.GetRefView(context.Background(), "stale"); err != nil || found {
		t.Errorf("the evicted view's row survived: found=%v err=%v", found, err)
	}
	if _, found, err := f.catalog.GetRefView(context.Background(), "fresh"); err != nil || !found {
		t.Errorf("the kept view's row went with the sweep: found=%v err=%v", found, err)
	}
}

// TestRefViewRetentionNeverEvictsALeasedGeneration pins the safety rule: the
// bounds decide what should go, and the guarded retire decides what may. A
// generation a live view is reading is refused and stays.
func TestRefViewRetentionNeverEvictsALeasedGeneration(t *testing.T) {
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 100,
	})
	stale := f.publishGeneration("stale")
	f.serve("stale", stale, f.now.Add(-8*time.Hour))

	lease := f.lifecycle.leases.Acquire(stale)
	defer lease.Release()

	if retired := f.lifecycle.sweepRefViewRetention(context.Background()); retired != 0 {
		t.Fatalf("the sweep retired %d generations while one was leased", retired)
	}
	if !f.liveGenerations()[stale] {
		t.Error("a leased generation was swept")
	}
}

// TestRefViewRetentionHonoursTheByteBudget pins the third bound against the
// sizes the publishes actually recorded: over budget, the least recently
// selected generation goes even though the count and the window have room.
func TestRefViewRetentionHonoursTheByteBudget(t *testing.T) {
	for _, pageSize := range []int{0, 2} {
		t.Run(fmt.Sprintf("pageSize=%d", pageSize), func(t *testing.T) {
			f := newRetentionFixture(t, RefViewRetention{
				RetainInactive:       24 * time.Hour,
				MaxCachedGenerations: 100,
			})
			f.lifecycle.refViewRetentionPageSize = pageSize
			served := f.publishGeneration("served")
			f.serve("served", served, f.now.Add(-time.Minute))
			oldest := f.publishGeneration("oldest")
			f.now = f.now.Add(time.Minute)
			newest := f.publishGeneration("newest")

			total := f.graphBytes()
			if total <= 0 {
				t.Fatalf("the publishes recorded no payload size (%d); the byte bound has nothing to read", total)
			}
			// A budget one byte under what the graph holds: exactly one generation has
			// to go, and it must be the least recently selected one.
			f.lifecycle.refViewRetention.MaxBytesPerGraph = total - 1

			if retired := f.lifecycle.sweepRefViewRetention(context.Background()); retired != 1 {
				t.Fatalf("the sweep retired %d generations, want the one over the budget", retired)
			}
			live := f.liveGenerations()
			if live[oldest] {
				t.Error("the oldest inactive generation survived the byte budget")
			}
			if !live[newest] {
				t.Error("the newest inactive generation was evicted first")
			}
			if !live[served] {
				t.Error("the byte budget evicted a generation a recently selected view is serving")
			}
		})
	}
}

// TestRefViewRetentionKeepsAnInFlightBuild pins the one thing the guarded
// retire cannot decide for itself. A generation a build is still writing is
// referenced by nothing and leased by nothing, so the retire would accept it,
// seal it under its own builder and fail the build — the janitor fighting the
// selection that asked for the view. So an in-flight build is kept out of the
// candidate scan, and only a building generation past the liveness window —
// one no builder is left behind — is collected.
func TestRefViewRetentionKeepsAnInFlightBuild(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 1,
	})
	served := f.publishGeneration("served")
	f.serve("served", served, f.now.Add(-time.Minute))

	// The graph is at its cap already, which is exactly when the candidate
	// loop starts handing generations to the retire.
	inFlight := f.beginGeneration("inflight", f.now)
	flightActive := f.beginGeneration("inflight-old", f.now.Add(-2*refViewBuildLiveness))
	flight, leader, ready, err := f.store.JoinPayloadBuildFlight(ctx, flightActive, false)
	if err != nil || !leader || ready {
		t.Fatalf("JoinPayloadBuildFlight: leader=%v ready=%v err=%v", leader, ready, err)
	}
	defer flight.Complete(nil)
	crashed := f.beginGeneration("crashed", f.now.Add(-2*refViewBuildLiveness))

	inventories, err := f.lifecycle.collectRefViewInventory(ctx)
	if err != nil {
		t.Fatalf("collectRefViewInventory: %v", err)
	}
	seen := map[int64]bool{}
	for _, inv := range inventories {
		for _, entry := range inv.entries {
			seen[entry.generationID] = true
		}
	}
	if seen[inFlight] {
		t.Errorf("recent in-flight generation %d leaked into collectRefViewInventory", inFlight)
	}
	if seen[flightActive] {
		t.Errorf("active-flight generation %d leaked into collectRefViewInventory", flightActive)
	}
	if !seen[served] || !seen[crashed] {
		t.Fatalf("inventory missing expected entries: seen=%v want served=%d crashed=%d", seen, served, crashed)
	}

	if retired := f.lifecycle.sweepRefViewRetention(ctx); retired != 1 {
		t.Fatalf("the sweep retired %d generations, want only the abandoned build's", retired)
	}
	live := f.liveGenerations()
	if !live[inFlight] {
		t.Error("the sweep collected a build that was still writing its payload")
	}
	if !live[flightActive] {
		t.Error("the sweep collected a build with an active build flight")
	}
	if live[crashed] {
		t.Error("the payload of a build nothing is running survived the sweep")
	}
	if !live[served] {
		t.Error("the generation a recently selected view is serving was evicted")
	}
	for _, id := range []int64{inFlight, flightActive} {
		row, found, err := f.catalog.GetViewGeneration(ctx, id)
		if err != nil || !found {
			t.Fatalf("read the in-flight generation %d: found=%v err=%v", id, found, err)
		}
		if row.State != store_sqlite.ViewGenerationBuilding {
			t.Errorf("in-flight generation %d is %s, want it left building", id, row.State)
		}
	}
}

// TestRefViewRetentionDefaults pins the shipped bounds and the rule that a
// zero knob is unset rather than "collect everything".
func TestRefViewRetentionDefaults(t *testing.T) {
	shipped := DefaultRefViewRetention()
	if shipped.RetainInactive != 7*24*time.Hour {
		t.Errorf("RetainInactive = %s, want 7d", shipped.RetainInactive)
	}
	if shipped.MaxCachedGenerations != 32 {
		t.Errorf("MaxCachedGenerations = %d, want 32", shipped.MaxCachedGenerations)
	}
	if shipped.MaxBytesPerGraph != 5<<30 {
		t.Errorf("MaxBytesPerGraph = %d, want 5GiB", shipped.MaxBytesPerGraph)
	}
	if got := (RefViewRetention{}).withDefaults(); got != shipped {
		t.Errorf("an unset configuration = %+v, want the shipped bounds %+v", got, shipped)
	}
	partial := RefViewRetention{MaxCachedGenerations: 4}.withDefaults()
	if partial.MaxCachedGenerations != 4 {
		t.Errorf("a configured cap was overwritten: %d", partial.MaxCachedGenerations)
	}
	if partial.RetainInactive != shipped.RetainInactive || partial.MaxBytesPerGraph != shipped.MaxBytesPerGraph {
		t.Errorf("an unset bound was not filled from the defaults: %+v", partial)
	}
}

func TestQueueRefViewRetirementIsDurableAndWaitsForLease(t *testing.T) {
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 100,
	})
	f.lifecycle.owed = map[int64]struct{}{}
	f.lifecycle.coordinators = map[string]*CheckoutCoordinator{}
	stale := f.publishGeneration("queued-stale")
	f.serve("queued-stale", stale, f.now.Add(-8*time.Hour))

	lease := f.lifecycle.leases.Acquire(stale)
	f.lifecycle.queueRefViewRetirements(context.Background())

	if _, found, err := f.catalog.GetRefView(context.Background(), "queued-stale"); err != nil || found {
		t.Fatalf("queued ref pointer survived: found=%v err=%v", found, err)
	}
	row, found, err := f.catalog.GetViewGeneration(context.Background(), stale)
	if err != nil || !found {
		t.Fatalf("read queued generation: found=%v err=%v", found, err)
	}
	if row.State != store_sqlite.ViewGenerationSuperseded {
		t.Fatalf("queued generation state = %s, want superseded", row.State)
	}

	// Lose the process-local queue as a restart would. The catalog state must
	// be sufficient for the worker to rediscover the generation.
	f.lifecycle.coordMu.Lock()
	delete(f.lifecycle.owed, stale)
	f.lifecycle.coordMu.Unlock()
	retired, pending, err := f.lifecycle.SweepDeferredRetirements(context.Background())
	// A leased generation is expected retention, not an operational error:
	// the worker keeps it pending and reports no error.
	if retired != 0 || !pending || err != nil {
		t.Fatalf("leased retirement = (%d,%v,%v), want (0,true,<nil>)", retired, pending, err)
	}
	if !f.liveGenerations()[stale] {
		t.Fatal("bounded worker deleted a leased ref-view generation")
	}

	lease.Release()
	for range 4 {
		retired, _, err = f.lifecycle.SweepDeferredRetirements(context.Background())
		if err != nil {
			t.Fatalf("retire released generation: %v", err)
		}
		if retired > 0 {
			break
		}
	}
	if f.liveGenerations()[stale] {
		t.Fatal("released queued ref-view generation was not collected")
	}
}

func TestQueueRefViewRetirementRejectsStalePointerCandidate(t *testing.T) {
	f := newRetentionFixture(t, RefViewRetention{})
	f.lifecycle.owed = map[int64]struct{}{}
	oldGeneration := f.publishGeneration("stale-candidate")
	replacement := f.publishGeneration("replacement")
	f.serve("moving-ref", replacement, f.now)

	released := f.lifecycle.releaseRefViewCandidate(context.Background(), retentionGraphID, refViewCandidate{
		generationID: oldGeneration,
		state:        store_sqlite.ViewGenerationReady,
		refViewID:    "moving-ref",
		routeEpoch:   0,
		lastSelected: f.now.Unix(),
		reason:       viewmetrics.EvictedStale,
	})
	if released {
		t.Fatal("stale ref-view candidate was released")
	}
	view, found, err := f.catalog.GetRefView(context.Background(), "moving-ref")
	if err != nil || !found {
		t.Fatalf("read replacement ref view: found=%v err=%v", found, err)
	}
	if view.ActiveGenerationID != replacement {
		t.Fatalf("replacement active generation = %d, want %d", view.ActiveGenerationID, replacement)
	}
	row, found, err := f.catalog.GetViewGeneration(context.Background(), oldGeneration)
	if err != nil || !found || row.State != store_sqlite.ViewGenerationReady {
		t.Fatalf("stale candidate mutated: found=%v state=%s err=%v", found, row.State, err)
	}
}

func TestReleaseRefViewGenerationRollsBackForNonReadyGeneration(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, RefViewRetention{})
	generationID := f.publishGeneration("already-superseded")
	if err := f.store.MarkPayloadGenerationSuperseded(ctx, generationID); err != nil {
		t.Fatalf("mark generation superseded: %v", err)
	}
	f.serve("superseded-ref", generationID, f.now)

	req := store_sqlite.ReleaseRefViewGenerationRequest{
		RefViewID:               "superseded-ref",
		GenerationID:            generationID,
		ExpectedRouteEpoch:      0,
		ExpectedLastSelected:    f.now.Unix(),
		ActiveBuildSince:        f.now.Add(-refViewBuildLiveness).Unix(),
		ExpectedGenerationState: store_sqlite.ViewGenerationReady,
	}
	released, err := f.catalog.ReleaseRefViewGeneration(ctx, req)
	if err == nil {
		t.Fatal("release of non-ready generation returned no error")
	}
	if released {
		t.Fatal("non-ready generation was reported released")
	}
	view, found, err := f.catalog.GetRefView(ctx, "superseded-ref")
	if err != nil || !found || view.ActiveGenerationID != generationID {
		t.Fatalf("rollback lost ref pointer: found=%v active=%d err=%v",
			found, view.ActiveGenerationID, err)
	}

	// Explicitly observed superseded state releases cleanly without an idle write.
	req.ExpectedGenerationState = store_sqlite.ViewGenerationSuperseded
	released, err = f.catalog.ReleaseRefViewGeneration(ctx, req)
	if err != nil || !released {
		t.Fatalf("release of observed superseded generation = (%v, %v), want (true, <nil>)", released, err)
	}
	if _, found, err := f.catalog.GetRefView(ctx, "superseded-ref"); err != nil || found {
		t.Fatalf("superseded ref pointer survived release: found=%v err=%v", found, err)
	}
	row, found, err := f.catalog.GetViewGeneration(ctx, generationID)
	if err != nil || !found || row.State != store_sqlite.ViewGenerationSuperseded {
		t.Fatalf("superseded generation state = %s (found=%v err=%v), want superseded", row.State, found, err)
	}
}

func TestQueueUnpointedCandidateDoesNotSupersedeNewlyPointedGeneration(t *testing.T) {
	f := newRetentionFixture(t, RefViewRetention{})
	f.lifecycle.owed = map[int64]struct{}{}
	generationID := f.publishGeneration("newly-pointed")
	f.serve("new-pointer", generationID, f.now)

	released := f.lifecycle.releaseRefViewCandidate(context.Background(), retentionGraphID, refViewCandidate{
		generationID: generationID,
		state:        store_sqlite.ViewGenerationReady,
		reason:       viewmetrics.EvictedStale,
	})
	if released {
		t.Fatal("unpointed candidate was released after a ref began serving it")
	}
	row, found, err := f.catalog.GetViewGeneration(context.Background(), generationID)
	if err != nil || !found || row.State != store_sqlite.ViewGenerationReady {
		t.Fatalf("newly pointed generation mutated: found=%v state=%s err=%v", found, row.State, err)
	}
	view, found, err := f.catalog.GetRefView(context.Background(), "new-pointer")
	if err != nil || !found || view.ActiveGenerationID != generationID {
		t.Fatalf("new pointer changed: found=%v active=%d err=%v",
			found, view.ActiveGenerationID, err)
	}
}

func TestQueueUnpointedRefViewRetirementPersistsBeforeQueue(t *testing.T) {
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 100,
	})
	f.lifecycle.owed = map[int64]struct{}{}
	unpointed := f.publishGeneration("unpointed")
	f.now = f.now.Add(8 * time.Hour)

	f.lifecycle.queueRefViewRetirements(context.Background())
	row, found, err := f.catalog.GetViewGeneration(context.Background(), unpointed)
	if err != nil || !found {
		t.Fatalf("read unpointed generation: found=%v err=%v", found, err)
	}
	if row.State != store_sqlite.ViewGenerationSuperseded {
		t.Fatalf("unpointed generation state = %s, want superseded", row.State)
	}
	f.lifecycle.coordMu.Lock()
	_, queued := f.lifecycle.owed[unpointed]
	f.lifecycle.coordMu.Unlock()
	if !queued {
		t.Fatal("durably superseded generation was not queued")
	}
}

func TestRefViewRetentionPagedDiscoveryBothJanitorsAndCrossGraphIsolation(t *testing.T) {
	const (
		graphA = "graph-a"
		graphB = "graph-b"
	)
	for _, mode := range []string{"sync", "deferred"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newRetentionFixture(t, RefViewRetention{
				RetainInactive:       time.Hour,
				MaxCachedGenerations: 3,
			})
			f.lifecycle.refViewRetentionPageSize = 2
			f.lifecycle.owed = map[int64]struct{}{}
			f.lifecycle.coordinators = map[string]*CheckoutCoordinator{}

			// Page 3 (oldest): eligible pointed generation on Graph A with nonzero RouteEpoch.
			oldA := f.publishGenerationInGraph(graphA, "old-a")
			staleTime := f.now.Add(-8 * time.Hour)
			if err := f.catalog.UpsertRefView(ctx, store_sqlite.RefView{
				RefViewID:               "old-a",
				GraphID:                 graphA,
				SelectorKind:            "git_ref",
				SelectorValue:           "refs/heads/old-a",
				EnrichmentProfile:       defaultEnrichmentProfile,
				DesiredTree:             "tree-old-a",
				ActiveGenerationID:      oldA,
				ActiveTree:              "tree-old-a",
				DesiredBuildFingerprint: "fp-old-a",
				ActiveBuildFingerprint:  "fp-old-a",
				RouteEpoch:              5,
				State:                   store_sqlite.RefViewReady,
				ExactView:               true,
				LastResolved:            staleTime.Unix(),
				LastSelected:            staleTime.Unix(),
			}); err != nil {
				t.Fatalf("UpsertRefView(old-a): %v", err)
			}

			// Page 2: unpointed, recent, in-budget control generation on Graph B.
			controlB := f.publishGenerationInGraph(graphB, "control-b")

			// Pages 1–2 (newest): full page+ of protected newer generations on Graph A.
			freshA := make([]int64, 3)
			for i := range freshA {
				name := fmt.Sprintf("fresh-a-%d", i)
				freshA[i] = f.publishGenerationInGraph(graphA, name)
				f.serveInGraph(graphA, name, freshA[i], f.now.Add(-time.Minute))
			}

			// Directly verify collectRefViewInventory exposes complete per-graph
			// entries (including unpointed ready rows and nonzero routeEpoch) before TTL.
			inventories, err := f.lifecycle.collectRefViewInventory(ctx)
			if err != nil {
				t.Fatalf("collectRefViewInventory: %v", err)
			}
			if len(inventories) != 2 || inventories[0].graphID != graphA || inventories[1].graphID != graphB {
				t.Fatalf("inventories = %+v, want [%s, %s]", inventories, graphA, graphB)
			}
			var sawOldA bool
			for _, e := range inventories[0].entries {
				if e.generationID == oldA && e.refViewID == "old-a" && e.routeEpoch == 5 {
					sawOldA = true
				}
			}
			if !sawOldA {
				t.Fatalf("graph-a inventory missing old-a with routeEpoch=5: %+v", inventories[0].entries)
			}
			if len(inventories[1].entries) != 1 ||
				inventories[1].entries[0].generationID != controlB ||
				inventories[1].entries[0].refViewID != "" ||
				inventories[1].entries[0].state != store_sqlite.ViewGenerationReady {
				t.Fatalf("graph-b inventory = %+v, want unpointed ready controlB=%d", inventories[1].entries, controlB)
			}

			if mode == "sync" {
				if retired := f.lifecycle.sweepRefViewRetention(ctx); retired != 1 {
					t.Fatalf("sweepRefViewRetention retired %d, want 1", retired)
				}
				if _, found, err := f.catalog.GetRefView(ctx, "old-a"); err != nil || found {
					t.Fatalf("old-a pointer survived sync sweep: found=%v err=%v", found, err)
				}
				liveA := f.liveGenerationsInGraph(graphA)
				if liveA[oldA] {
					t.Fatalf("oldA=%d survived sync sweep", oldA)
				}
				for _, id := range freshA {
					if !liveA[id] {
						t.Errorf("protected freshA=%d evicted", id)
					}
				}
				if !f.liveGenerationsInGraph(graphB)[controlB] {
					t.Errorf("graph-b controlB=%d was evicted by graph-a pressure", controlB)
				}
				if retired := f.lifecycle.sweepRefViewRetention(ctx); retired != 0 {
					t.Fatalf("second sync sweep retired %d, want 0", retired)
				}
				return
			}

			// Deferred mode: verify durable pointer release, superseded state, and
			// owedRetirementSet membership immediately before SweepDeferredRetirements.
			f.lifecycle.queueRefViewRetirements(ctx)
			if _, found, err := f.catalog.GetRefView(ctx, "old-a"); err != nil || found {
				t.Fatalf("old-a pointer survived deferred queue: found=%v err=%v", found, err)
			}
			rowA, found, err := f.catalog.GetViewGeneration(ctx, oldA)
			if err != nil || !found || rowA.State != store_sqlite.ViewGenerationSuperseded {
				t.Fatalf("oldA state = %s (found=%v err=%v), want superseded", rowA.State, found, err)
			}
			owed := f.lifecycle.owedRetirementSet()
			if len(owed) != 1 {
				t.Fatalf("owedRetirementSet = %v, want only oldA=%d", owed, oldA)
			}
			if _, ok := owed[oldA]; !ok {
				t.Fatalf("oldA=%d missing from owedRetirementSet=%v", oldA, owed)
			}
			rowB, found, err := f.catalog.GetViewGeneration(ctx, controlB)
			if err != nil || !found || rowB.State != store_sqlite.ViewGenerationReady {
				t.Fatalf("controlB mutated: state=%s found=%v err=%v", rowB.State, found, err)
			}
			for _, id := range freshA {
				row, found, err := f.catalog.GetViewGeneration(ctx, id)
				if err != nil || !found || row.State != store_sqlite.ViewGenerationReady {
					t.Errorf("freshA=%d mutated: state=%s found=%v err=%v", id, row.State, found, err)
				}
			}
			// Subsequent pass must not evict any additional generation.
			f.lifecycle.queueRefViewRetirements(ctx)
			owed2 := f.lifecycle.owedRetirementSet()
			if len(owed2) != 1 {
				t.Fatalf("second deferred pass queued extra generations: %v", owed2)
			}
		})
	}
}

func TestRefViewRetentionExactPageMultipleNewerInsertAndCancel(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 100,
	})
	var seeded [4]int64
	for i := range seeded {
		seeded[i] = f.publishGeneration(fmt.Sprintf("p%d", i))
	}

	// Exact page multiple (4 rows, pageSize=2 -> 3 generation calls including empty
	// terminal page) with a concurrent newer insertion between page 1 and page 2.
	var genCalls, ptrCalls int
	var newerID int64
	inventories, err := f.lifecycle.collectRefViewInventoryWith(
		ctx, 2,
		func(callCtx context.Context, filter store_sqlite.ViewGenerationFilter) ([]store_sqlite.ViewGeneration, error) {
			genCalls++
			rows, err := f.catalog.ListViewGenerations(callCtx, filter)
			if genCalls == 1 && err == nil {
				newerID = f.publishGeneration("newer-mid-walk")
			}
			return rows, err
		},
		func(callCtx context.Context, ids []int64) (map[int64]store_sqlite.RefViewPointer, error) {
			ptrCalls++
			return f.catalog.ListRefViewPointersByGenerations(callCtx, ids)
		},
	)
	if err != nil {
		t.Fatalf("collectRefViewInventoryWith: %v", err)
	}
	if genCalls != 3 || ptrCalls != 2 {
		t.Fatalf("query counts = (gen=%d, ptr=%d), want (3, 2)", genCalls, ptrCalls)
	}
	if len(inventories) != 1 {
		t.Fatalf("inventories = %d, want 1 (got %+v)", len(inventories), inventories)
	}
	if len(inventories[0].entries) != 4 {
		t.Fatalf("inventory entries = %d, want exact 4 (got %+v)", len(inventories[0].entries), inventories[0].entries)
	}
	seen := map[int64]int{}
	for _, e := range inventories[0].entries {
		seen[e.generationID]++
		if e.generationID == newerID {
			t.Fatalf("concurrent newer generation %d leaked into descending walk", newerID)
		}
	}
	for _, id := range seeded {
		if seen[id] != 1 {
			t.Errorf("generation %d seen %d times, want 1", id, seen[id])
		}
	}

	// Mid-walk context cancellation strictly between page 1 (after both
	// generation and pointer queries complete) and page 2 must return error
	// with zero partial inventory.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelGenCalls := 0
	cancelPtrCalls := 0
	partial, err := f.lifecycle.collectRefViewInventoryWith(
		cancelCtx, 2,
		func(callCtx context.Context, filter store_sqlite.ViewGenerationFilter) ([]store_sqlite.ViewGeneration, error) {
			cancelGenCalls++
			return f.catalog.ListViewGenerations(callCtx, filter)
		},
		func(callCtx context.Context, ids []int64) (map[int64]store_sqlite.RefViewPointer, error) {
			cancelPtrCalls++
			ptrs, err := f.catalog.ListRefViewPointersByGenerations(callCtx, ids)
			if cancelPtrCalls == 1 {
				cancel()
			}
			return ptrs, err
		},
	)
	if !errors.Is(err, context.Canceled) || partial != nil {
		t.Fatalf("canceled walk = (%v, %v), want (nil, context.Canceled)", partial, err)
	}
	if cancelGenCalls != 1 || cancelPtrCalls != 1 {
		t.Fatalf("between-page cancel calls = (gen=%d, ptr=%d), want (1, 1)", cancelGenCalls, cancelPtrCalls)
	}

	// Page-2 listing error must refuse partial totals.
	wantErr := errors.New("page-2 failure")
	errCalls := 0
	partial, err = f.lifecycle.collectRefViewInventoryWith(
		ctx, 2,
		func(callCtx context.Context, filter store_sqlite.ViewGenerationFilter) ([]store_sqlite.ViewGeneration, error) {
			errCalls++
			if errCalls == 2 {
				return nil, wantErr
			}
			return f.catalog.ListViewGenerations(callCtx, filter)
		},
		f.catalog.ListRefViewPointersByGenerations,
	)
	if !errors.Is(err, wantErr) || partial != nil {
		t.Fatalf("page-2 error walk = (%v, %v), want (nil, %v)", partial, err, wantErr)
	}

	// Pointer moving from a newer page-1 generation back to an older page-2
	// generation mid-walk (both normal epoch advance and delete-and-recreate
	// where route_epoch resets to 0) must not double-count the view as kept twice.
	for _, tc := range []struct {
		name      string
		initEpoch int64
		nextEpoch int64
	}{
		{name: "epoch-advance", initEpoch: 1, nextEpoch: 2},
		{name: "recreate-epoch-reset", initEpoch: 5, nextEpoch: 0},
	} {
		moveFixture := newRetentionFixture(t, RefViewRetention{
			RetainInactive:       24 * time.Hour,
			MaxCachedGenerations: 1,
		})
		oldGen := moveFixture.publishGeneration("move-old")
		moveFixture.now = moveFixture.now.Add(time.Minute)
		midGen := moveFixture.publishGeneration("move-mid")
		moveFixture.now = moveFixture.now.Add(time.Minute)
		newGen := moveFixture.publishGeneration("move-new")
		moveFixture.serveInGraphAtEpoch(retentionGraphID, "moving-view", newGen, moveFixture.now.Add(-time.Minute), tc.initEpoch)

		movePage := 0
		movedInv, err := moveFixture.lifecycle.collectRefViewInventoryWith(
			ctx, 2,
			moveFixture.catalog.ListViewGenerations,
			func(callCtx context.Context, ids []int64) (map[int64]store_sqlite.RefViewPointer, error) {
				movePage++
				ptrs, err := moveFixture.catalog.ListRefViewPointersByGenerations(callCtx, ids)
				if movePage == 1 {
					moveFixture.serveInGraphAtEpoch(retentionGraphID, "moving-view", oldGen, moveFixture.now, tc.nextEpoch)
				}
				return ptrs, err
			},
		)
		if err != nil {
			t.Fatalf("%s: collectRefViewInventoryWith (pointer move): %v", tc.name, err)
		}
		if len(movedInv) != 1 || len(movedInv[0].entries) != 3 {
			t.Fatalf("%s: pointer-move inventory = %+v, want 1 graph with 3 entries", tc.name, movedInv)
		}
		pointedCount := 0
		for _, entry := range movedInv[0].entries {
			if entry.refViewID != "" {
				pointedCount++
				if entry.generationID != oldGen || entry.routeEpoch != tc.nextEpoch {
					t.Fatalf("%s: kept pointer on generation %d epoch %d, want oldGen=%d epoch=%d",
						tc.name, entry.generationID, entry.routeEpoch, oldGen, tc.nextEpoch)
				}
			}
		}
		if pointedCount != 1 {
			t.Fatalf("%s: pointed entries = %d, want 1 (midGen=%d newGen=%d oldGen=%d)",
				tc.name, pointedCount, midGen, newGen, oldGen)
		}
		evictions := moveFixture.lifecycle.refViewEvictions(movedInv[0])
		if len(evictions) != 2 || evictions[0].generationID != midGen || evictions[1].generationID != newGen {
			t.Fatalf("%s: evictions after deduplicating moved pointer = %+v, want [midGen=%d, newGen=%d]",
				tc.name, evictions, midGen, newGen)
		}
	}
}

func TestRefViewRetentionReSelectionLiveBuildAndChildFence(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 100,
	})
	staleTime := f.now.Add(-8 * time.Hour)

	// (a) Same-tree TouchRefViewSelection advances last_selected at the same epoch.
	genTouch := f.publishGeneration("touch")
	f.serve("view-touch", genTouch, staleTime)
	if err := f.catalog.TouchRefViewSelection(ctx, store_sqlite.TouchRefViewSelectionRequest{
		RefViewID:          "view-touch",
		ExpectedRouteEpoch: 0,
		ActiveRef:          "refs/heads/view-touch",
		ActiveCommit:       "commit-touch",
		LastResolved:       f.now.Unix(),
		LastSelected:       f.now.Unix(),
	}); err != nil {
		t.Fatalf("TouchRefViewSelection: %v", err)
	}
	if f.lifecycle.releaseRefViewCandidate(ctx, retentionGraphID, refViewCandidate{
		generationID: genTouch,
		state:        store_sqlite.ViewGenerationReady,
		refViewID:    "view-touch",
		routeEpoch:   0,
		lastSelected: staleTime.Unix(),
	}) {
		t.Fatal("stale candidate released after TouchRefViewSelection")
	}

	// (b) Moved-tree UpdateRefViewDesire bumps route_epoch while keeping last_selected constant.
	genEpoch := f.publishGeneration("epoch")
	f.serve("view-epoch", genEpoch, staleTime)
	if err := f.catalog.UpdateRefViewDesire(ctx, store_sqlite.UpdateRefViewDesireRequest{
		RefViewID:               "view-epoch",
		DesiredRef:              "refs/heads/view-epoch",
		DesiredCommit:           "commit-moved",
		DesiredTree:             "tree-moved",
		DesiredBuildFingerprint: "fp-moved",
		State:                   store_sqlite.RefViewBuilding,
		LastResolved:            staleTime.Unix(),
		LastSelected:            staleTime.Unix(),
	}); err != nil {
		t.Fatalf("UpdateRefViewDesire: %v", err)
	}
	if f.lifecycle.releaseRefViewCandidate(ctx, retentionGraphID, refViewCandidate{
		generationID: genEpoch,
		state:        store_sqlite.ViewGenerationReady,
		refViewID:    "view-epoch",
		routeEpoch:   0,
		lastSelected: staleTime.Unix(),
	}) {
		t.Fatal("stale candidate released after UpdateRefViewDesire epoch bump")
	}

	// (c) AdoptRefViewGeneration moves active_generation_id and route_epoch.
	genAdoptOld := f.publishGeneration("adopt-old")
	genAdoptNew := f.publishGeneration("adopt-new")
	f.serve("view-adopt", genAdoptOld, staleTime)
	if err := f.catalog.AdoptRefViewGeneration(ctx, store_sqlite.AdoptRefViewGenerationRequest{
		RefViewID:                       "view-adopt",
		ExpectedRouteEpoch:              0,
		ExpectedDesiredTree:             "tree-view-adopt",
		ExpectedDesiredBuildFingerprint: "fp-view-adopt",
		GenerationID:                    genAdoptNew,
		ActiveRef:                       "refs/heads/view-adopt",
		ActiveCommit:                    "commit-adopt",
		ActiveTree:                      "tree-view-adopt",
		ActiveBuildFingerprint:          "fp-view-adopt",
		ExactView:                       true,
		LastResolved:                    f.now.Unix(),
		LastSelected:                    f.now.Unix(),
	}); err != nil {
		t.Fatalf("AdoptRefViewGeneration: %v", err)
	}
	if f.lifecycle.releaseRefViewCandidate(ctx, retentionGraphID, refViewCandidate{
		generationID: genAdoptOld,
		state:        store_sqlite.ViewGenerationReady,
		refViewID:    "view-adopt",
		routeEpoch:   0,
		lastSelected: staleTime.Unix(),
	}) {
		t.Fatal("stale candidate released after AdoptRefViewGeneration")
	}

	// (d) Stale selector with a live ref_view_builds claim is protected from cascade delete.
	genClaimed := f.publishGeneration("live-build-view")
	f.serve("view-live-build", genClaimed, staleTime)
	if _, err := f.catalog.ClaimRefViewBuild(ctx, store_sqlite.RefViewBuild{
		BuildID:            "build-live",
		RefViewID:          "view-live-build",
		DesiredRef:         "refs/heads/view-live-build",
		DesiredCommit:      "commit-next",
		DesiredTree:        "tree-next",
		BaseGenerationID:   0,
		EnrichmentProfile:  defaultEnrichmentProfile,
		BuildFingerprint:   "fp-next",
		CapturedRouteEpoch: 0,
		State:              store_sqlite.ViewGenerationBuilding,
		BuildToken:         "token-live",
		CreatedAt:          f.now.Add(-time.Minute).Unix(),
		LastProgress:       f.now.Add(-time.Second).Unix(),
	}, 0); err != nil {
		t.Fatalf("ClaimRefViewBuild: %v", err)
	}
	if f.lifecycle.releaseRefViewCandidate(ctx, retentionGraphID, refViewCandidate{
		generationID: genClaimed,
		state:        store_sqlite.ViewGenerationReady,
		refViewID:    "view-live-build",
		routeEpoch:   0,
		lastSelected: staleTime.Unix(),
	}) {
		t.Fatal("stale selector with live ref_view_builds claim was released")
	}

	// End-to-end synchronous sweep on two separate stale views:
	// 1. Stale view with live ref_view_builds claim -> pointer preserved.
	// 2. Unclaimed stale parent with a fresh child -> pointer released, parent
	//    superseded, but payload kept alive by the child fence.
	e2e := newRetentionFixture(t, RefViewRetention{
		RetainInactive:       time.Hour,
		MaxCachedGenerations: 100,
	})
	e2eStale := e2e.now.Add(-8 * time.Hour)
	claimedGen := e2e.publishGeneration("e2e-claimed")
	e2e.serve("e2e-claimed", claimedGen, e2eStale)
	if _, err := e2e.catalog.ClaimRefViewBuild(ctx, store_sqlite.RefViewBuild{
		BuildID:            "e2e-build-live",
		RefViewID:          "e2e-claimed",
		DesiredRef:         "refs/heads/e2e-claimed",
		DesiredCommit:      "commit-e2e",
		DesiredTree:        "tree-e2e-next",
		BaseGenerationID:   0,
		EnrichmentProfile:  defaultEnrichmentProfile,
		BuildFingerprint:   "fp-e2e-next",
		CapturedRouteEpoch: 0,
		State:              store_sqlite.ViewGenerationBuilding,
		BuildToken:         "token-e2e-live",
		CreatedAt:          e2e.now.Add(-time.Minute).Unix(),
		LastProgress:       e2e.now.Add(-time.Second).Unix(),
	}, 0); err != nil {
		t.Fatalf("e2e ClaimRefViewBuild: %v", err)
	}

	parentGen := e2e.publishGeneration("e2e-parent")
	e2e.serve("e2e-parent", parentGen, e2eStale)
	childGen, _, err := e2e.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind:        refViewOwnerKind,
		GraphID:          retentionGraphID,
		LayerID:          "e2e-child",
		GenerationKind:   CommitLayerGenerationKind,
		BaseGenerationID: parentGen,
		TreeOID:          "tree-e2e-child",
		CreatedAt:        e2e.now.Unix(),
	})
	if err != nil {
		t.Fatalf("BeginPayloadGeneration(child): %v", err)
	}
	if err := e2e.store.PublishPayloadGeneration(ctx, childGen, e2e.now.Unix()); err != nil {
		t.Fatalf("PublishPayloadGeneration(child): %v", err)
	}
	e2e.serve("e2e-child", childGen, e2e.now.Add(-time.Minute))

	if retired := e2e.lifecycle.sweepRefViewRetention(ctx); retired != 0 {
		t.Fatalf("e2e sweepRefViewRetention retired %d, want 0", retired)
	}
	if _, found, err := e2e.catalog.GetRefView(ctx, "e2e-claimed"); err != nil || !found {
		t.Fatalf("claimed stale pointer was deleted: found=%v err=%v", found, err)
	}
	if _, found, err := e2e.catalog.GetRefView(ctx, "e2e-parent"); err != nil || found {
		t.Fatalf("unclaimed stale parent pointer survived: found=%v err=%v", found, err)
	}
	parentRow, found, err := e2e.catalog.GetViewGeneration(ctx, parentGen)
	if err != nil || !found || parentRow.State != store_sqlite.ViewGenerationSuperseded {
		t.Fatalf("parent generation after sweep = (found=%v state=%s err=%v), want live superseded",
			found, parentRow.State, err)
	}
	if !e2e.liveGenerations()[parentGen] || !e2e.liveGenerations()[childGen] {
		t.Fatalf("child fence failed to preserve parent=%d or child=%d", parentGen, childGen)
	}

	// Pointed generation in a non-servable state must refuse release and log at Warn.
	obsCore, obsLogs := observer.New(zapcore.WarnLevel)
	e2e.lifecycle.logger = zap.New(obsCore)
	if e2e.lifecycle.releaseRefViewCandidate(ctx, retentionGraphID, refViewCandidate{
		generationID: parentGen,
		state:        store_sqlite.ViewGenerationFailed,
		refViewID:    "e2e-claimed",
		routeEpoch:   0,
		lastSelected: staleTime.Unix(),
		reason:       viewmetrics.EvictedStale,
	}) {
		t.Fatal("releaseRefViewCandidate accepted a pointed failed generation")
	}
	if obsLogs.Len() != 1 || obsLogs.All()[0].Level != zapcore.WarnLevel {
		t.Fatalf("warn logs = %d (%v), want 1 Warn entry", obsLogs.Len(), obsLogs.All())
	}
	if _, found, err := e2e.catalog.GetRefView(ctx, "e2e-claimed"); err != nil || !found {
		t.Fatalf("ref view deleted after non-servable refusal: found=%v err=%v", found, err)
	}
}

func benchSeedProtectedRefViews(b *testing.B, store *store_sqlite.Store, now time.Time, count int) *CheckoutLifecycle {
	b.Helper()
	ctx := context.Background()
	catalog := store.Catalog()
	selected := now.Add(-time.Minute).Unix()
	for i := range count {
		name := fmt.Sprintf("bench-%04d", i)
		genID, _, err := store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
			OwnerKind:      refViewOwnerKind,
			GraphID:        retentionGraphID,
			LayerID:        name,
			GenerationKind: CommitLayerGenerationKind,
			TreeOID:        "tree-" + name,
			CreatedAt:      now.Unix(),
		})
		if err != nil {
			b.Fatalf("BeginPayloadGeneration(%s): %v", name, err)
		}
		if err := store.PublishPayloadGeneration(ctx, genID, now.Unix()); err != nil {
			b.Fatalf("PublishPayloadGeneration(%s): %v", name, err)
		}
		if err := catalog.UpsertRefView(ctx, store_sqlite.RefView{
			RefViewID:               name,
			GraphID:                 retentionGraphID,
			SelectorKind:            "git_ref",
			SelectorValue:           "refs/heads/" + name,
			EnrichmentProfile:       defaultEnrichmentProfile,
			DesiredTree:             "tree-" + name,
			ActiveGenerationID:      genID,
			ActiveTree:              "tree-" + name,
			DesiredBuildFingerprint: "fp-" + name,
			ActiveBuildFingerprint:  "fp-" + name,
			State:                   store_sqlite.RefViewReady,
			ExactView:               true,
			LastResolved:            selected,
			LastSelected:            selected,
		}); err != nil {
			b.Fatalf("UpsertRefView(%s): %v", name, err)
		}
	}
	return &CheckoutLifecycle{
		store:            store,
		catalog:          catalog,
		leases:           graphview.NewLeaseManager(),
		logger:           zap.NewNop(),
		now:              func() time.Time { return now },
		refViewRetention: RefViewRetention{RetainInactive: 24 * time.Hour, MaxCachedGenerations: 32}.withDefaults(),
	}
}

func BenchmarkRefViewRetentionSweep(b *testing.B) {
	now := time.Unix(1_000_000_000, 0)
	ctx := context.Background()

	b.Run("SmallInventory_12", func(b *testing.B) {
		store := builderOpenStore(b, "bench-small")
		lifecycle := benchSeedProtectedRefViews(b, store, now, 12)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if retired := lifecycle.sweepRefViewRetention(ctx); retired != 0 {
				b.Fatalf("retired %d protected generations, want 0", retired)
			}
		}
	})

	b.Run("MultiPage_1200_ConcurrentWriter", func(b *testing.B) {
		store := builderOpenStore(b, "bench-multipage")
		lifecycle := benchSeedProtectedRefViews(b, store, now, 1200)
		catalog := store.Catalog()
		var (
			commits       atomic.Int64
			peakHeapInuse atomic.Uint64
			stop          = make(chan struct{})
			wg            sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			ts := now.Unix()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ts++
				if err := catalog.TouchRefViewSelection(ctx, store_sqlite.TouchRefViewSelectionRequest{
					RefViewID:          "bench-0000",
					ExpectedRouteEpoch: 0,
					ActiveRef:          "refs/heads/bench-0000",
					ActiveCommit:       "commit-bench",
					LastResolved:       ts,
					LastSelected:       ts,
				}); err == nil {
					commits.Add(1)
				}
			}
		}()
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			var ms runtime.MemStats
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					runtime.ReadMemStats(&ms)
					for prev := peakHeapInuse.Load(); ms.HeapInuse > prev; prev = peakHeapInuse.Load() {
						if peakHeapInuse.CompareAndSwap(prev, ms.HeapInuse) {
							break
						}
					}
				}
			}
		}()
		b.ReportAllocs()
		commits.Store(0)
		peakHeapInuse.Store(0)
		start := time.Now()
		b.ResetTimer()
		for range b.N {
			if retired := lifecycle.sweepRefViewRetention(ctx); retired != 0 {
				b.Fatalf("retired %d protected generations, want 0", retired)
			}
		}
		b.StopTimer()
		elapsed := time.Since(start)
		close(stop)
		wg.Wait()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapInuse > peakHeapInuse.Load() {
			peakHeapInuse.Store(ms.HeapInuse)
		}
		b.ReportMetric(float64(peakHeapInuse.Load()), "peak-heap-inuse-B")
		if elapsed > 0 {
			b.ReportMetric(float64(commits.Load())/elapsed.Seconds(), "writer-commits/s")
		}
	})

	b.Run("WarmSelectorHit", func(b *testing.B) {
		builderIsolateGit(b)
		repo := builderTempDir(b, "refview-warm-bench")
		builderGit(b, repo, "init", "--initial-branch=main")
		builderWriteTree(b, repo, builderTreeA())
		builderGit(b, repo, "add", "-A")
		builderGit(b, repo, "commit", "-m", "A")
		treeA := builderGit(b, repo, "rev-parse", "HEAD^{tree}")
		commitA := builderGit(b, repo, "rev-parse", "HEAD^{commit}")
		builderGit(b, repo, "update-ref", "refs/heads/warm", commitA)

		store := builderOpenStore(b, "bench-warm")
		builderIndex(b, store, repo)
		catalog := store.Catalog()
		graphID := GraphIDFor(builderRepoPrefix)
		ts := time.Now().Unix()
		if err := catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
			FamilyID:          "family-bench-warm",
			CommonDirIdentity: filepath.Join(repo, ".git"),
			State:             reconcile.FamilyStateReady,
			CreatedAt:         ts,
			LastSeen:          ts,
		}); err != nil {
			b.Fatalf("UpsertRepositoryFamily: %v", err)
		}
		if err := catalog.AllocateCheckout(ctx, store_sqlite.Checkout{
			CheckoutID:     "checkout-bench-warm",
			Incarnation:    "incarnation-bench-warm",
			FamilyID:       "family-bench-warm",
			RootPath:       repo,
			GitDir:         filepath.Join(repo, ".git"),
			AdminName:      "@main",
			State:          store_sqlite.CheckoutStateReady,
			DesiredMode:    store_sqlite.CheckoutModeDedicated,
			EffectiveMode:  store_sqlite.CheckoutModeDedicated,
			HeadRef:        "refs/heads/main",
			HeadTree:       treeA,
			LastAccessible: ts,
			LastSeen:       ts,
		}); err != nil {
			b.Fatalf("AllocateCheckout: %v", err)
		}
		if err := catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
			GraphID:         graphID,
			OwnerCheckoutID: "checkout-bench-warm",
			RepoPrefix:      builderRepoPrefix,
			FamilyID:        "family-bench-warm",
			IsPrimaryBase:   true,
			State:           reconcile.GraphStateReady,
		}); err != nil {
			b.Fatalf("UpsertDedicatedGraph: %v", err)
		}
		mgr, err := NewRefViewManager(RefViewManagerConfig{
			Store:   store,
			Builder: builderNewBuilder(store),
			Config:  config.Default().Index,
			Logger:  zap.NewNop(),
		})
		if err != nil {
			b.Fatalf("NewRefViewManager: %v", err)
		}
		b.Cleanup(func() { _ = mgr.Close() })
		req := RefViewRequest{
			GraphID:       graphID,
			SelectorKind:  gitstate.ViewSelectorGitRef,
			SelectorValue: "refs/heads/warm",
			RepoDir:       repo,
			RepoPrefix:    builderRepoPrefix,
			WorkspaceID:   builderRepoPrefix,
			ProjectID:     builderRepoPrefix,
		}
		first, err := mgr.EnsureRefView(ctx, req)
		if err != nil || first.State != store_sqlite.RefViewReady {
			b.Fatalf("warm EnsureRefView = (%+v, %v), want ready", first, err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			res, err := mgr.EnsureRefView(ctx, req)
			if err != nil || res.State != store_sqlite.RefViewReady || res.Built {
				b.Fatalf("EnsureRefView = (%+v, %v), want warm ready hit", res, err)
			}
		}
	})
}
