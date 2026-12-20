package indexer

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
)

const (
	chainHelperEdit = "package fixture\n\nfunc Helper() {\n\t// first working-tree edit\n}\n"
	chainCallerEdit = "package fixture\n\nfunc Run() {\n\tCompute(Options{})\n\t// second working-tree edit\n}\n"
	chainIslandEdit = "package fixture\n\nfunc Island() {\n\t// third working-tree edit\n}\n"
)

type dirtyChainFixture struct {
	f      *coordinatorFixture
	c      *CheckoutCoordinator
	commit int64
	d1     int64
	d2     int64
}

func newDirtyChainFixture(t *testing.T, cfg CheckoutCoordinatorConfig) *dirtyChainFixture {
	t.Helper()
	f := newCoordinatorFixture(t)
	c := f.inertCoordinator(t, cfg)
	builderWriteFile(t, f.worktree, "helper.go", chainHelperEdit)
	first := coordinatorReconcile(t, c)
	if !first.DirtyBuilt || first.CommitGenerationID <= 0 || first.DirtyGenerationID <= 0 {
		t.Fatalf("the first cycle did not route a stack: %+v", first)
	}
	builderWriteFile(t, f.worktree, "caller.go", chainCallerEdit)
	d2, _ := buildDirtyOver(t, f, c, c.builder, first.DirtyGenerationID, nil, true)
	routeDirtySlot(t, f, d2)
	return &dirtyChainFixture{f: f, c: c, commit: first.CommitGenerationID, d1: first.DirtyGenerationID, d2: d2}
}

// buildDirtyOver builds a working-tree generation of the checkout's current
// disk over parent (0 = the base corpus) through the production builder,
// with the coordinator's identity (optionally mutated). withManifest=false
// builds it the way a binary without manifests did.
func buildDirtyOver(
	t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, b *SparseGenerationBuilder,
	parent int64, mutate func(*GenerationIdentity), withManifest bool,
) (int64, BuildReport) {
	t.Helper()
	ctx := context.Background()
	var base LayerBase = f.store
	if parent > 0 {
		row, found := f.generation(parent)
		if !found {
			t.Fatalf("parent generation %d does not exist", parent)
		}
		materializer := graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases, Logger: zap.NewNop()}
		view, err := materializer.MaterializeRefView(ctx, row.GraphID, parent)
		if err != nil {
			t.Fatalf("materialize parent %d: %v", parent, err)
		}
		defer view.Close()
		base = c.ancestryLayerBase(view)
	}
	identity := c.dirtyIdentity(f.graphID, parent)
	if mutate != nil {
		mutate(&identity)
	}
	req := DirtyLayerRequest{
		Identity: identity, Base: base, CheckoutRoot: f.worktree,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	}
	if withManifest {
		generationID, report, err := b.BuildDirtyLayer(ctx, req)
		if err != nil {
			t.Fatalf("build a working-tree generation over %d: %v", parent, err)
		}
		return generationID, report
	}
	snap, err := gitstate.SampleDirty(ctx, f.worktree)
	if err != nil {
		t.Fatalf("sample: %v", err)
	}
	target, err := source.NewFilesystemSource(f.worktree)
	if err != nil {
		t.Fatalf("open checkout: %v", err)
	}
	defer target.Close()
	changes, err := dirtyLayerDiskTruthContext(ctx, dirtyLayerChanges(snap), target)
	if err != nil {
		t.Fatalf("changes: %v", err)
	}
	generationID, report, err := b.Build(ctx, BuildRequest{
		Identity: StampDirtyLayerIdentity(req.Identity, snap), Base: base, Target: target, Changes: changes,
		RootPath: f.worktree, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("build a manifest-less working-tree generation over %d: %v", parent, err)
	}
	return generationID, report
}

func routeDirtySlot(t *testing.T, f *coordinatorFixture, generationID int64) {
	t.Helper()
	route := f.route()
	err := f.catalog.FlipCheckoutRouteSlot(context.Background(), store_sqlite.FlipCheckoutRouteSlotRequest{
		CheckoutID: f.checkoutID, Slot: store_sqlite.RouteSlotDirty, GenerationID: generationID,
		ExpectedRouteEpoch: route.RouteEpoch, State: store_sqlite.RouteActive,
	})
	if err != nil {
		t.Fatalf("route generation %d: %v", generationID, err)
	}
}

func (x *dirtyChainFixture) sample(t *testing.T) gitstate.DirtySnapshot {
	t.Helper()
	sample, err := x.c.sampler.Sample(context.Background())
	if err != nil {
		t.Fatalf("sample: %v", err)
	}
	return sample
}

func (x *dirtyChainFixture) commitRow(t *testing.T) store_sqlite.ViewGeneration {
	t.Helper()
	row, found := x.f.generation(x.commit)
	if !found {
		t.Fatalf("commit generation %d does not exist", x.commit)
	}
	return row
}
