package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
)

type dedicatedDeltaFixture struct {
	builder      *SparseGenerationBuilder
	request      dedicatedBuilderFixtureRequest
	baseClaim    store_sqlite.DedicatedBaseBuildClaim
	base         LayerBase
	materializer *graphview.Materializer
	git          func(...string) string
}

func newDedicatedDeltaFixture(t testing.TB) dedicatedDeltaFixture {
	t.Helper()
	ctx := context.Background()
	builder, request, git := privateDedicatedBuilderFixture(t)
	for name, content := range map[string]string{
		"dependent.go": "package dedicated\nfunc Dependent() string { return Committed() }\n",
		"stable.go":    "package dedicated\nfunc Unrelated() int { return 7 }\n",
		"delete.go":    "package dedicated\nfunc Removed() bool { return true }\n",
		"rename.go":    "package dedicated\nfunc Renamed() bool { return true }\n",
	} {
		if err := os.WriteFile(filepath.Join(request.RootPath, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("-c", "user.name=Delta Test", "-c", "user.email=delta@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "full lower fixture")
	request.Identity.TreeOID, request.Identity.ProvenanceCommitOID = git("rev-parse", "HEAD^{tree}"), git("rev-parse", "HEAD")
	catalog := builder.Store.Catalog()
	authority, err := catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: request.Identity.GraphID, Owner: store_sqlite.DedicatedBaseOwner{CheckoutID: request.Identity.CheckoutID, Incarnation: "private-incarnation"}, Token: "delta-fixture-authority",
	})
	if err != nil {
		t.Fatal(err)
	}
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{Authority: authority,
		Identity: store_sqlite.DedicatedBaseIdentity{TreeOID: request.Identity.TreeOID, ConfigHash: request.Identity.ConfigHash,
			ExtractorVersions: request.Identity.ExtractorVersions, ResolverVersion: request.Identity.ResolverVersion}})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{Desire: desire, AttemptToken: "delta-fixture-full", CreatedAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err != nil {
		t.Fatal(err)
	}
	materializer := &graphview.Materializer{Store: builder.Store, Catalog: catalog, Leases: graphview.NewLeaseManager(), Logger: builder.Logger}
	view, err := materializer.MaterializeRefView(ctx, claim.Desire.Authority.GraphID, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close) // Registered after Store.Close, so the real read lease drains first.
	return dedicatedDeltaFixture{builder: builder, request: request, baseClaim: claim,
		base: commitLayerBase{Reader: view.Reader, corpus: builder.Store.AtGeneration(id)}, materializer: materializer, git: git}
}

func (f dedicatedDeltaFixture) reserve(t testing.TB, tree string) ClaimedDedicatedDeltaRequest {
	t.Helper()
	ctx := context.Background()
	catalog := f.builder.Store.Catalog()
	p, _, err := catalog.DedicatedBasePublication(ctx, f.baseClaim.Desire.Authority.GraphID)
	if err != nil {
		t.Fatal(err)
	}
	identity := f.baseClaim.Desire.Identity
	identity.TreeOID = tree
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: f.baseClaim.Desire.Authority, ExpectedDesiredEpoch: p.Desire.Epoch, Identity: identity,
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, ExpectedActiveGenerationID: f.baseClaim.GenerationID, AttemptToken: fmt.Sprintf("delta-attempt-%d", desire.Epoch),
		BaseGenerationID: f.baseClaim.GenerationID, LowerViewFingerprint: fmt.Sprintf("test-full-lower-%d", f.baseClaim.GenerationID), CreatedAt: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ClaimedDedicatedDeltaRequest{Claim: claim, Base: f.base, BaseTreeOID: f.request.Identity.TreeOID,
		RepoDir: f.request.RootPath, RootPath: f.request.RootPath, WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID}
}

func (f dedicatedDeltaFixture) commit(t testing.TB) string {
	t.Helper()
	f.git("add", "-A")
	f.git("-c", "user.name=Delta Test", "-c", "user.email=delta@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "delta target")
	return f.git("rev-parse", "HEAD^{tree}")
}

// This bounded oracle compares structural node identities and edge endpoint/kind
// MULTISETS, not timestamps or all metadata fields. Duplicate edges are retained.
func dedicatedDeltaStructure(reader graph.Reader) ([]string, []string) {
	var nodes, edges []string
	for _, node := range reader.AllNodes() {
		nodes = append(nodes, node.ID)
	}
	for _, edge := range reader.AllEdges() {
		edges = append(edges, fmt.Sprintf("%s\x00%s\x00%v", edge.From, edge.To, edge.Kind))
	}
	sort.Strings(nodes)
	sort.Strings(edges)
	return nodes, edges
}

func (f dedicatedDeltaFixture) assertColdStructure(t *testing.T, ctx context.Context, request ClaimedDedicatedDeltaRequest, id int64, verify func(graph.Reader, graph.Reader)) {
	t.Helper()
	// Deliberately index the same target in mutable gen0 only in this isolated
	// fixture. Dedicated materialization must neither inherit it nor duplicate it.
	target, err := source.NewGitTreeSource(ctx, f.request.RootPath, request.Claim.Desire.Identity.TreeOID)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	cold := f.builder.Store.AtGeneration(0)
	idx := New(cold, f.builder.Registry, f.builder.Config, f.builder.Logger)
	idx.SetRepoPrefix(f.request.RepoPrefix)
	idx.SetWorkspaceID(f.request.WorkspaceID)
	idx.SetProjectID(f.request.ProjectID)
	idx.SetContentSource(target)
	_, err = idx.IndexCtx(ctx, f.request.RootPath)
	idx.Close()
	if err != nil {
		t.Fatal(err)
	}
	view, err := f.materializer.MaterializeRefView(ctx, request.Claim.Desire.Authority.GraphID, id)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	gotNodes, gotEdges := dedicatedDeltaStructure(view.Reader)
	wantNodes, wantEdges := dedicatedDeltaStructure(cold)
	if len(wantNodes) == 0 || len(wantEdges) == 0 {
		t.Fatal("cold positive control has no nodes/edges")
	}
	if !reflect.DeepEqual(gotNodes, wantNodes) || !reflect.DeepEqual(gotEdges, wantEdges) {
		t.Fatalf("delta/cold structural mismatch:\nnodes got=%v want=%v\nedges got=%v want=%v", gotNodes, wantNodes, gotEdges, wantEdges)
	}
	if verify != nil {
		verify(view.Reader, cold)
	}
}

// Full payload parity uses an independently allocated, fully built positive
// dedicated root with the SAME source root and complete output context. A fresh
// database prevents catalog ready reuse. The separate gen0 structural control
// remains above; its observed builtin scope difference is not normalized away.
func (f dedicatedDeltaFixture) coldPositive(t *testing.T, ctx context.Context, request ClaimedDedicatedDeltaRequest) graph.Reader {
	t.Helper()
	store := builderOpenStoreAt(t, filepath.Join(t.TempDir(), "cold-positive.sqlite"))
	t.Cleanup(func() { _ = store.Close() })
	catalog := store.Catalog()
	owner := request.Claim.Desire.Authority
	family := store_sqlite.RepositoryFamily{FamilyID: owner.FamilyID, CommonDirIdentity: filepath.Join(f.request.RootPath, ".git"), State: "active"}
	if err := catalog.UpsertRepositoryFamily(ctx, family); err != nil {
		t.Fatal(err)
	}
	checkout := store_sqlite.Checkout{CheckoutID: owner.Owner.CheckoutID, Incarnation: owner.Owner.Incarnation,
		FamilyID: family.FamilyID, RootPath: f.request.RootPath, GitDir: family.CommonDirIdentity, AdminName: "main",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
		HeadTree: request.Claim.Desire.Identity.TreeOID, HeadCommit: f.git("rev-parse", "HEAD")}
	if err := catalog.UpsertCheckout(ctx, checkout); err != nil {
		t.Fatal(err)
	}
	if err := catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{GraphID: owner.GraphID, OwnerCheckoutID: checkout.CheckoutID,
		RepoPrefix: owner.RepoPrefix, FamilyID: family.FamilyID, IsPrimaryBase: true, State: store_sqlite.DedicatedGraphReady}); err != nil {
		t.Fatal(err)
	}
	authority, err := catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: owner.GraphID, Owner: owner.Owner, Token: "cold-positive-authority"})
	if err != nil {
		t.Fatal(err)
	}
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{Authority: authority, Identity: request.Claim.Desire.Identity})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "cold-positive-full", ProvenanceCommitOID: checkout.HeadCommit, CreatedAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if claim.GenerationID <= 0 || claim.BaseGenerationID != 0 || claim.Status != "allocated" {
		t.Fatalf("cold control did not allocate a new full root: %+v", claim)
	}
	builder := *f.builder
	builder.Store = store
	id, report, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: f.request.RootPath, WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID})
	if err != nil || id != claim.GenerationID || report.Coalesced {
		t.Fatalf("cold full id=%d report=%+v err=%v", id, report, err)
	}
	if _, err := catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err != nil {
		t.Fatal(err)
	}
	materializer := graphview.Materializer{Store: store, Catalog: catalog, Leases: graphview.NewLeaseManager(), Logger: builder.Logger}
	view, err := materializer.MaterializeRefView(ctx, owner.GraphID, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	return view.Reader
}
