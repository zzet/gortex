package indexer

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

type coordinatorAncestryFixture struct {
	c               *CheckoutCoordinator
	request         dedicatedBuilderFixtureRequest
	otherCheckoutID string
}

func newCoordinatorAncestryFixture(t testing.TB) coordinatorAncestryFixture {
	t.Helper()
	f := newCoordinatorFixture(t)
	request := dedicatedBuilderFixtureRequest{
		Identity: GenerationIdentity{OwnerKind: checkoutLayerOwnerKind, GraphID: f.graphID,
			CheckoutID: f.primaryID, GenerationKind: "dedicated", TreeOID: f.treeA,
			ConfigHash: "ancestry-config", ExtractorVersions: "ancestry-extractors", ResolverVersion: "ancestry-resolver"},
		RootPath: f.primary, RepoPrefix: builderRepoPrefix,
	}
	c := &CheckoutCoordinator{
		store: f.store, catalog: f.catalog,
		leases: f.leases, logger: zap.NewNop(),
	}
	return coordinatorAncestryFixture{c: c, request: request, otherCheckoutID: f.checkoutID}
}

func (f coordinatorAncestryFixture) node(name, file string) *graph.Node {
	return &graph.Node{ID: f.request.RepoPrefix + "/" + file + "::" + name,
		Name: name, Kind: graph.KindFunction, RepoPrefix: f.request.RepoPrefix,
		FilePath: f.request.RepoPrefix + "/" + file, Language: "go"}
}

func (f coordinatorAncestryFixture) generation(t testing.TB, parent int64, kind string, nodes []*graph.Node, masks []store_sqlite.FileMask, tombstones []string) int64 {
	t.Helper()
	ctx := context.Background()
	id, handle, err := f.c.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: f.request.Identity.OwnerKind, GraphID: f.request.Identity.GraphID,
		CheckoutID: f.request.Identity.CheckoutID, GenerationKind: kind,
		BaseGenerationID: parent, TreeOID: f.request.Identity.TreeOID,
		ConfigHash: f.request.Identity.ConfigHash, ExtractorVersions: f.request.Identity.ExtractorVersions,
		ResolverVersion: f.request.Identity.ResolverVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	handle.AddBatch(nodes, nil)
	if err := handle.SetFileMasks(masks); err != nil {
		t.Fatal(err)
	}
	if err := handle.SetNodeTombstones(tombstones); err != nil {
		t.Fatal(err)
	}
	if err := f.c.store.PublishPayloadGeneration(ctx, id, 100); err != nil {
		t.Fatal(err)
	}
	return id
}

// coordinatorParsedAncestry uses the actual full inventory and public physical
// builder to seed a small committed root. Later empty deltas intentionally do
// not repeat its nodes or incoming edges.
func coordinatorParsedAncestry(t *testing.T) (*coordinatorFixture, *CheckoutCoordinator, []int64, string) {
	t.Helper()
	f := newCoordinatorFixture(t)
	builderWriteFile(t, f.worktree, "ancestry_target.go", "package fixture\n\nfunc AncestryTarget() {}\n")
	builderWriteFile(t, f.worktree, "ancestry_caller.go", "package fixture\n\nfunc AncestryCaller() { AncestryTarget() }\n")
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "ancestry root")
	tree := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	target, err := source.NewGitTreeSource(ctx, f.worktree, tree)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	plan, _, err := planDedicatedSnapshot(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	changes := make([]LayerPathChange, 0, len(plan.indexed))
	for _, path := range plan.indexed {
		changes = append(changes, LayerPathChange{Path: path, Kind: LayerPathAdded})
	}
	identity := GenerationIdentity{OwnerKind: checkoutLayerOwnerKind, GraphID: f.graphID,
		CheckoutID: f.primaryID, GenerationKind: "dedicated", TreeOID: tree,
		ConfigHash: "ancestry-config", ExtractorVersions: "ancestry-extractors", ResolverVersion: "ancestry-resolver"}
	builder := builderNewBuilder(f.store)
	root, report, err := builder.Build(ctx, BuildRequest{Identity: identity, Base: graph.New(), Target: target,
		Changes: changes, RootPath: f.worktree, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix})
	if err != nil || root <= 0 || report.NodeCount == 0 {
		t.Fatalf("real root: id=%d report=%+v err=%v", root, report, err)
	}
	callerID := builderRepoPrefix + "/ancestry_caller.go::AncestryCaller"
	if f.store.AtGeneration(root).GetNode(callerID) == nil {
		t.Fatal("real root did not parse the unchanged caller")
	}
	ids := []int64{root}
	for range 2 {
		id, _, err := f.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
			OwnerKind: checkoutLayerOwnerKind, GraphID: f.graphID, CheckoutID: f.primaryID,
			GenerationKind: "dedicated", BaseGenerationID: ids[len(ids)-1], TreeOID: tree,
			ConfigHash: identity.ConfigHash, ExtractorVersions: identity.ExtractorVersions, ResolverVersion: identity.ResolverVersion})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.PublishPayloadGeneration(ctx, id, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return f, f.inertCoordinator(t, CheckoutCoordinatorConfig{}), ids, tree
}
