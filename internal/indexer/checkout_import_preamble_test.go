//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestImportPreambleKeepsLegacyAndUnsupportedEvidenceInTheLane(t *testing.T) {
	oldPaths := importInteractivePaths
	importInteractivePaths = 2
	t.Cleanup(func() { importInteractivePaths = oldPaths })
	for _, mode := range []string{"legacy base", "unsupported HEAD proof"} {
		t.Run(mode, func(t *testing.T) {
			var f *coordinatorFixture
			if mode == "legacy base" {
				f = newCoordinatorFixture(t)
			} else {
				f = newCommittedBaseFixture(t).coordinatorFixture
			}
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
			if out := c.reconcile(t.Context()); out.Err != nil {
				t.Fatal(out.Err)
			}
			if mode == "unsupported HEAD proof" {
				if err := os.Mkdir(filepath.Join(f.primary, ".git", "reftable"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 4; i++ {
				builderWriteFile(t, f.worktree, fmt.Sprintf("fallback_%d.go", i), fmt.Sprintf("package fixture\nfunc Fallback%d() {}\n", i))
			}
			sample, err := c.sampler.Sample(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			gate := NewViewBuildGate()
			gate.Open()
			release, err := gate.Acquire(t.Context(), ViewBuildBackground)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			detached := false
			lane := &importBuildLane{gate: gate, detach: func() bool { detached = true; return true }}
			ctx := context.WithValue(t.Context(), importBuildLaneKey{}, lane)
			finish, err := c.prepareImportPreamble(ctx, sample, f.route())
			if err != nil {
				t.Fatal(err)
			}
			finish()
			if detached || !gate.Stats().Active || lane.preparationRelease != nil {
				t.Fatal("unproven preamble escaped ordinary yieldable admission")
			}
		})
	}
}

func TestImportPreambleRetainsAncestryAndRefusesMovedInputs(t *testing.T) {
	requireTrustedChangeStampsUpFront(t)
	oldPaths := importInteractivePaths
	importInteractivePaths = 2
	t.Cleanup(func() { importInteractivePaths = oldPaths })
	for _, change := range []string{"route", "correction", "HEAD", "stop"} {
		t.Run(change, func(t *testing.T) {
			f := newCommittedBaseFixture(t)
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
			if out := c.reconcile(t.Context()); out.Err != nil {
				t.Fatal(out.Err)
			}
			requireImportReadSetProof(t, c)
			for i := 0; i < 4; i++ {
				builderWriteFile(t, f.worktree, fmt.Sprintf("preamble_%d.go", i), fmt.Sprintf("package fixture\nfunc Preamble%d() {}\n", i))
			}
			sample, err := c.sampler.Sample(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			route := f.route()
			generationsBefore := len(f.generations())
			heldBefore := c.leases.Held()
			gate := NewViewBuildGate()
			gate.Open()
			release, err := gate.Acquire(t.Context(), ViewBuildBackground)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { release() }()
			lane := &importBuildLane{
				gate:   gate,
				detach: func() bool { release(); release = func() {}; return true },
				resume: func(ctx context.Context, _ bool) (context.Context, error) {
					next, err := gate.Acquire(ctx, ViewBuildBackground)
					if err == nil {
						release = next
					}
					return ctx, err
				},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = context.WithValue(ctx, importBuildLaneKey{}, lane)
			finish, err := c.prepareImportPreamble(ctx, sample, route)
			if err != nil {
				t.Fatal(err)
			}
			defer finish()
			if !lane.detached || gate.Stats().Active {
				t.Fatal("read-only preamble did not release the physical lane")
			}
			if f.route() != route || len(f.generations()) != generationsBefore {
				t.Fatal("read-only preamble changed the catalog or published payload")
			}
			commit, found := f.generation(route.CommitGenerationID)
			if !found || !c.leases.InUse(commit.GenerationID) || !c.leases.InUse(commit.BaseGenerationID) {
				t.Fatal("read-only preamble did not retain the complete immutable ancestry")
			}
			foreground, err := gate.Acquire(t.Context(), ViewBuildInteractive)
			if err != nil {
				t.Fatal(err)
			}
			foreground()
			want := ErrDirtySnapshotChanged
			switch change {
			case "route":
				want = errRouteMoved
				if err := f.catalog.FlipCheckoutRoute(t.Context(), store_sqlite.FlipCheckoutRouteRequest{
					CheckoutID: f.checkoutID, ExpectedRouteEpoch: route.RouteEpoch, GraphID: route.GraphID,
					CommitGenerationID: route.CommitGenerationID, DirtyGenerationID: route.DirtyGenerationID, State: route.State,
				}); err != nil {
					t.Fatal(err)
				}
			case "correction":
				rows := f.store.AtGeneration(commit.BaseGenerationID).GetFileNodes(builderRepoPrefix + "/core.go")
				if len(rows) == 0 {
					t.Fatal("immutable ancestor fixture has no actual file nodes")
				}
				if rows[0].Meta == nil {
					rows[0].Meta = map[string]any{}
				}
				rows[0].Meta["preamble_epoch_fixture"] = "corrected"
				epochBefore := f.store.GenerationCorrectionEpoch(commit.BaseGenerationID)
				correction, err := f.store.BeginDerivedCorrection(t.Context(), store_sqlite.DerivedCorrectionRequest{
					GenerationID: commit.BaseGenerationID, Pass: "preamble_epoch_fixture", ToVersion: 1,
					EdgeKinds: []graph.EdgeKind{graph.EdgeReadsEnv},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := correction.ReplaceSourceEdges(t.Context(), nil, nil, []*graph.Node{rows[0]}); err != nil {
					t.Fatal(err)
				}
				if _, err := correction.Finish(t.Context()); err != nil {
					t.Fatal(err)
				}
				if f.store.GenerationCorrectionEpoch(commit.BaseGenerationID) == epochBefore {
					t.Fatal("fixture performed no actual ancestor correction")
				}
			case "HEAD":
				builderGit(t, f.worktree, "add", "preamble_0.go")
				builderGit(t, f.worktree, "commit", "-m", "move HEAD during preamble")
			case "stop":
				want = context.Canceled
				cancel()
			}
			afterChange := f.route()
			if _, err := lane.reenter(ctx, false); !errors.Is(err, want) {
				t.Fatalf("%s reentry = %v, want refusal %v", change, err, want)
			}
			if f.route() != afterChange || len(f.generations()) != generationsBefore {
				t.Fatal("refused preamble mutated the route or published a generation")
			}
			finish()
			finish()
			if c.leases.Held() != heldBefore {
				t.Fatalf("refused preamble leaked ancestry: before=%d after=%d", heldBefore, c.leases.Held())
			}
			slotCtx, stopSlot := context.WithTimeout(t.Context(), time.Second)
			defer stopSlot()
			slot, err := gate.acquireImportPreparation(slotCtx)
			if err != nil {
				t.Fatal(err)
			}
			slot()
		})
	}
}

// TestImportPreambleDeclinesWhenTheRoutedCommitCannotBeOpened covers a routed
// commit layer whose ancestry no longer materializes, for example one built
// over a base the family's graph owner has since replaced. The preamble is a
// read-only hint, so it must hand the cycle back to ordinary admission rather
// than fail the reconcile that would rebuild that layer.
func TestImportPreambleDeclinesWhenTheRoutedCommitCannotBeOpened(t *testing.T) {
	requireTrustedChangeStampsUpFront(t)
	oldPaths := importInteractivePaths
	importInteractivePaths = 2
	t.Cleanup(func() { importInteractivePaths = oldPaths })
	f := newCommittedBaseFixture(t)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	if out := c.reconcile(t.Context()); out.Err != nil {
		t.Fatal(out.Err)
	}
	requireImportReadSetProof(t, c)
	for i := 0; i < 4; i++ {
		builderWriteFile(t, f.worktree, fmt.Sprintf("unopenable_%d.go", i), fmt.Sprintf("package fixture\nfunc Unopenable%d() {}\n", i))
	}
	sample, err := c.sampler.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	route := f.route()
	commit, found := f.generation(route.CommitGenerationID)
	if !found || commit.BaseGenerationID <= 0 {
		t.Fatal("fixture routed no commit layer over a committed base")
	}
	if err := f.catalog.SetViewGenerationState(t.Context(), commit.BaseGenerationID, store_sqlite.ViewGenerationFailed); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.generationLayerReader(t.Context(), route.CommitGenerationID); err == nil {
		t.Fatal("fixture commit layer still opens; the test would not reach the failure")
	}
	heldBefore := c.leases.Held()
	gate := NewViewBuildGate()
	gate.Open()
	release, err := gate.Acquire(t.Context(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { release() }()
	lane := &importBuildLane{
		gate:   gate,
		detach: func() bool { release(); release = func() {}; return true },
		resume: func(ctx context.Context, _ bool) (context.Context, error) {
			next, err := gate.Acquire(ctx, ViewBuildBackground)
			if err == nil {
				release = next
			}
			return ctx, err
		},
	}
	ctx := context.WithValue(t.Context(), importBuildLaneKey{}, lane)
	finish, err := c.prepareImportPreamble(ctx, sample, route)
	if err != nil {
		t.Fatalf("an unopenable routed commit failed the preamble: %v", err)
	}
	finish()
	if lane.detached || !gate.Stats().Active || lane.preparationRelease != nil {
		t.Fatal("a declined preamble did not return the cycle to ordinary admission")
	}
	if c.leases.Held() != heldBefore {
		t.Fatalf("a declined preamble leaked leases: before=%d after=%d", heldBefore, c.leases.Held())
	}
}

func TestReconcileRebuildsRoutedCommitAfterDedicatedOwnerSwitch(t *testing.T) {
	requireTrustedChangeStampsUpFront(t)
	oldPaths := importInteractivePaths
	importInteractivePaths = 2
	t.Cleanup(func() { importInteractivePaths = oldPaths })
	f := newCommittedBaseFixture(t)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	ctx := t.Context()
	if out := c.reconcile(ctx); out.Err != nil {
		t.Fatal(out.Err)
	}
	requireImportReadSetProof(t, c)
	route := f.route()
	commit, found := f.generation(route.CommitGenerationID)
	if !found || commit.BaseGenerationID <= 0 {
		t.Fatal("fixture routed no commit layer over a committed base")
	}
	oldRoot, found := f.generation(commit.BaseGenerationID)
	if !found || oldRoot.BaseGenerationID != 0 {
		t.Fatal("fixture has no dedicated full root")
	}

	builderGit(t, f.primary, "worktree", "add", "-b", "replacement", filepath.Join(filepath.Dir(f.worktree), "replacement"))
	replacementOwner := f.siblingCheckout("replacement")
	replacement, _, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: oldRoot.OwnerKind, GraphID: oldRoot.GraphID, CheckoutID: replacementOwner,
		GenerationKind: oldRoot.GenerationKind, TreeOID: oldRoot.TreeOID, ProvenanceCommitOID: oldRoot.ProvenanceCommitOID,
		ConfigHash: oldRoot.ConfigHash, ExtractorVersions: oldRoot.ExtractorVersions,
		ResolverVersion: oldRoot.ResolverVersion, DependencyRevision: oldRoot.DependencyRevision,
		CreatedAt: oldRoot.CreatedAt + 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CopyPayloadGeneration(ctx, oldRoot.GenerationID, replacement, builderRepoPrefix); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PublishPayloadGeneration(ctx, replacement, oldRoot.PublishedAt+1); err != nil {
		t.Fatal(err)
	}
	// Install the exact post-switch catalog state with the old route retained.
	// The guarded upsert cannot change a publisher-owned graph's owner.
	db, err := sql.Open("sqlite", f.storePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE dedicated_graphs SET owner_checkout_id=?, active_generation_id=? WHERE graph_id=?`,
		replacementOwner, replacement, f.graphID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE view_generations SET state=? WHERE generation_id=?`,
		store_sqlite.ViewGenerationSuperseded, oldRoot.GenerationID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	heldBefore := c.leases.Held()
	if _, closeOld, err := c.generationLayerReader(ctx, route.CommitGenerationID); err == nil {
		closeOld()
		t.Fatal("the routed commit still opens over the former owner's root")
	}
	for i := 0; i < 4; i++ {
		builderWriteFile(t, f.worktree, fmt.Sprintf("owner_switch_%d.go", i), fmt.Sprintf("package fixture\nfunc OwnerSwitch%d() {}\n", i))
	}
	gate := NewViewBuildGate()
	gate.Open()
	release, err := gate.Acquire(ctx, ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { release() }()
	detached := false
	lane := &importBuildLane{
		gate: gate,
		detach: func() bool {
			detached = true
			release()
			release = func() {}
			return true
		},
		resume: func(ctx context.Context, _ bool) (context.Context, error) {
			next, err := gate.Acquire(ctx, ViewBuildBackground)
			if err == nil {
				release = next
			}
			return ctx, err
		},
	}
	lane.resumeFlip = func(ctx context.Context) (context.Context, error) { return lane.resume(ctx, false) }
	preambleDeclined := false
	c.importPreambleBarrier = func(context.Context) {
		preambleDeclined = detached && !lane.detached && lane.preparationRelease == nil && gate.Stats().Active
	}
	out := c.reconcile(context.WithValue(ctx, importBuildLaneKey{}, lane))
	if !preambleDeclined {
		t.Fatal("the read-only import preamble did not decline and restore ordinary admission")
	}
	if out.Err != nil || out.BasePinned {
		t.Fatalf("reconcile failed to leave the former owner's base: pin=%v err=%v", out.BasePinned, out.Err)
	}
	after := f.route()
	rebuilt, found := f.generation(after.CommitGenerationID)
	if after.State != store_sqlite.RouteActive || !found || rebuilt.GenerationID == commit.GenerationID || rebuilt.BaseGenerationID != replacement {
		t.Fatalf("reconcile left route on commit %d, base %d, state %s; want a new active commit over %d",
			after.CommitGenerationID, rebuilt.BaseGenerationID, after.State, replacement)
	}
	_, closeRebuilt, err := c.generationLayerReader(ctx, rebuilt.GenerationID)
	if err != nil {
		t.Fatalf("open rebuilt routed commit: %v", err)
	}
	closeRebuilt()
	if c.leases.Held() != heldBefore {
		t.Fatalf("reconcile leaked leases: before=%d after=%d", heldBefore, c.leases.Held())
	}
}
