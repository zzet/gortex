//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestImportFoldPlanningRestoresFallbackAndDeclineOwnership(t *testing.T) {
	// The modes share one chain at the compaction depth. The three declines
	// are read-only — each asserts the routed chain, the leases, the
	// preparation slot and the catalog are as it found them — so they run
	// first; mutable_ancestry, the one mode that publishes and routes a fold,
	// runs last.
	f, c, lifecycle := mcpChainFixture(t, builderTreeA(), false)
	var chained CheckoutCycle
	for i := 0; i < dirtyChainCompactionDepth; i++ {
		chained = mcpEdit(t, lifecycle, f, func() { foldWiringEdits[i](t, f) })
	}
	if chained.DirtyChainDepth != dirtyChainCompactionDepth {
		t.Fatalf("chain depth=%d, want %d", chained.DirtyChainDepth, dirtyChainCompactionDepth)
	}
	for _, mode := range []string{"missing_generation", "cancelled", "reentry_failure", "mutable_ancestry"} {
		t.Run(mode, func(t *testing.T) {
			out := chained
			if route := f.route(); route.DirtyGenerationID != out.DirtyGenerationID {
				t.Fatalf("an earlier mode moved the routed chain: route %d, chain top %d", route.DirtyGenerationID, out.DirtyGenerationID)
			}
			base, closeBase, err := c.generationLayerReader(t.Context(), out.DirtyGenerationID)
			if err != nil {
				t.Fatal(err)
			}
			_, eligible, err := c.builder.importPreparationEpochs(t.Context(), BuildRequest{
				Base: base, importBatch: true,
				Changes:            []LayerPathChange{{Path: "fold", Kind: LayerPathAdded}},
				importReadSetReady: func(context.Context) bool { return true },
			})
			closeBase()
			if err != nil || eligible {
				t.Fatalf("fixture must retain mutable generation-zero ancestry: eligible=%v err=%v", eligible, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.cycleMu.Lock()
			defer c.cycleMu.Unlock()
			ctx = c.gate.withAttempt(ctx, "poll", f.checkoutID, nil)
			release, err := c.gate.Acquire(ctx, ViewBuildBackground)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { release() }()
			resumed := 0
			admissionErr := &ViewBuildQueueFullError{Priority: ViewBuildBackground, Limit: 1}
			lane := &importBuildLane{
				gate:   c.gate,
				detach: func() bool { release(); release = func() {}; return true },
				resume: func(ctx context.Context, yieldable bool) (context.Context, error) {
					if yieldable {
						t.Error("fallback did not explicitly restore the protected caller lane")
					}
					if mode == "reentry_failure" {
						return ctx, admissionErr
					}
					next, err := c.gate.Acquire(ctx, ViewBuildBackground)
					if err == nil {
						release = next
						resumed++
					}
					return ctx, err
				},
			}
			lane.resumeFlip = func(ctx context.Context) (context.Context, error) { return lane.resume(ctx, false) }
			ctx = context.WithValue(ctx, importBuildLaneKey{}, lane)
			entered := false
			c.importFoldPlanningBarrier = func(context.Context) {
				entered = true
				if !lane.detached || c.gate.Stats().Active {
					t.Error("read-only fold preparation kept the physical lane")
				}
				if mode == "cancelled" {
					cancel()
				}
			}
			defer func() { c.importFoldPlanningBarrier = nil }()
			route := f.route()
			before := route.DirtyGenerationID
			heldBefore := c.leases.Held()
			if mode == "missing_generation" {
				out.DirtyGenerationID = 1 << 50
			}
			c.foldImportChain(ctx, out.CommitGenerationID, &route, &out)
			if !entered {
				t.Fatal("fold preparation barrier was not reached")
			}
			wantResumed, wantActive := 1, true
			switch mode {
			case "mutable_ancestry":
				// The fallback reacquires for payload mutation and again for
				// the route flip after the off-lane prewarm. The routed fold
				// leaves nothing to write, so the lane stays released.
				wantResumed, wantActive = 2, false
			case "cancelled", "reentry_failure":
				wantResumed, wantActive = 0, false
			}
			if resumed != wantResumed || c.gate.Stats().Active != wantActive {
				t.Fatalf("resumed=%d active=%v, want %d/%v", resumed, c.gate.Stats().Active, wantResumed, wantActive)
			}
			if mode == "reentry_failure" {
				// The optional fold reports no further payload write. The lane
				// stays detached, so a later write must still ask for it and
				// see the refusal.
				if _, err := resumeImportBuildLane(ctx, false); !errors.Is(err, admissionErr) {
					t.Fatalf("later admission returned %v, want %v", err, admissionErr)
				}
			}
			if c.leases.Held() != heldBefore {
				t.Fatalf("planning leaked ancestry: before=%d after=%d", heldBefore, c.leases.Held())
			}
			slotCtx, stopSlot := context.WithTimeout(t.Context(), time.Second)
			defer stopSlot()
			slotRelease, err := c.gate.acquireImportPreparation(slotCtx)
			if err != nil {
				t.Fatal(err)
			}
			slotRelease()
			if mode == "mutable_ancestry" {
				if !out.ImportFolded || f.route().DirtyGenerationID == before {
					t.Fatal("one-shot fallback did not publish and route its fold")
				}
				chainAssertFlat(t, f, "mutable-import-fold-fallback")
				history := c.gate.RecentBuilds()
				if len(history) == 0 {
					t.Fatal("missing import attempt")
				}
				last := history[len(history)-1]
				if last.RouteDirty != out.DirtyGenerationID || last.Dirty == nil || last.Dirty.GenerationID != last.RouteDirty || last.Dirty.BaseGeneration != out.CommitGenerationID || last.Dirty.CommittedStage != "published" {
					t.Fatalf("fold receipt does not identify routed generation %d: %+v payload=%+v", out.DirtyGenerationID, last, last.Dirty)
				}
			} else if f.route().DirtyGenerationID != before || out.ImportFolded {
				t.Fatal("declined preparation changed the routed chain")
			}
			for _, generation := range f.generations() {
				if generation.State == store_sqlite.ViewGenerationBuilding {
					t.Fatalf("preparation left an unfinished generation %d", generation.GenerationID)
				}
			}
		})
	}
}
