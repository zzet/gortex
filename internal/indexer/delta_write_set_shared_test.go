package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/parser"
)

// deltaWriteSetTree is the closure-heavy shape: one hub that calls every leaf,
// nine satellites beside it, and `leaves` leaf files the hub drags into the
// closure. `edited` applies a body-only edit to the ten non-leaf files — no
// signature, no identity, so every leaf re-derives to exactly what the layer
// below already holds.
func deltaWriteSetTree(leaves int, edited bool) map[string]string {
	tree := make(map[string]string, leaves+10)
	hub := "package dedicated\n\nfunc Hub() {\n"
	for i := range leaves {
		name := fmt.Sprintf("Leaf%03d", i)
		tree[fmt.Sprintf("leaf%03d.go", i)] = fmt.Sprintf("package dedicated\n\nfunc %s() {\n}\n", name)
		hub += "\t" + name + "()\n"
	}
	if edited {
		hub += "\tLeaf000()\n"
	}
	hub += "}\n"
	tree["hub.go"] = hub
	for i := range 9 {
		body := "\tLeaf000()\n"
		if edited {
			body += "\tLeaf000()\n"
		}
		tree[fmt.Sprintf("sat%d.go", i)] = fmt.Sprintf("package dedicated\n\nfunc Sat%d() {\n%s}\n", i, body)
	}
	return tree
}

func deltaWriteSetWriteTree(t testing.TB, root string, tree map[string]string) {
	t.Helper()
	for name, body := range tree {
		full := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// deltaWriteSetPayloadPaths is the payload census for one generation: every
// path it physically carries a node, an edge or a files-inventory row at.
func deltaWriteSetPayloadPaths(t *testing.T, store *store_sqlite.Store, repoPrefix string, generationID int64) []string {
	t.Helper()
	handle := store.AtGeneration(generationID)
	seen := map[string]struct{}{}
	for _, node := range handle.AllNodes() {
		if node != nil && node.FilePath != "" {
			seen[node.FilePath] = struct{}{}
		}
	}
	for _, edge := range handle.AllEdges() {
		if edge != nil && edge.FilePath != "" {
			seen[edge.FilePath] = struct{}{}
		}
	}
	rows, err := handle.FileMetasForRepo(repoPrefix)
	if err != nil {
		t.Fatalf("FileMetasForRepo: %v", err)
	}
	for _, row := range rows {
		seen[row.FilePath] = struct{}{}
	}
	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

// deltaWriteSetFixture is a dedicated base over one tree, ready for exactly
// one committed-base delta over it.
type deltaWriteSetFixture struct {
	builder   *SparseGenerationBuilder
	request   dedicatedBuilderFixtureRequest
	baseClaim store_sqlite.DedicatedBaseBuildClaim
	baseID    int64
	base      LayerBase
	git       func(...string) string
}

func newDeltaWriteSetFixture(t testing.TB, tree map[string]string) deltaWriteSetFixture {
	t.Helper()
	return newDeltaWriteSetFixtureWithRegistry(t, tree, builderRegistry())
}

func newDeltaWriteSetFixtureWithRegistry(t testing.TB, tree map[string]string, registry *parser.Registry) deltaWriteSetFixture {
	t.Helper()
	ctx := context.Background()
	builder, request, git := privateDedicatedBuilderFixtureWithRegistry(t, registry)
	deltaWriteSetWriteTree(t, request.RootPath, tree)
	git("add", "-A")
	git("-c", "user.name=Delta Test", "-c", "user.email=delta@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "-qm", "write-set fixture")
	request.Identity.TreeOID = git("rev-parse", "HEAD^{tree}")
	request.Identity.ProvenanceCommitOID = git("rev-parse", "HEAD")

	catalog := builder.Store.Catalog()
	authority, err := catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: request.Identity.GraphID,
		Owner:   store_sqlite.DedicatedBaseOwner{CheckoutID: request.Identity.CheckoutID, Incarnation: "private-incarnation"},
		Token:   "delta-write-set-authority",
	})
	if err != nil {
		t.Fatal(err)
	}
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: authority,
		Identity: store_sqlite.DedicatedBaseIdentity{TreeOID: request.Identity.TreeOID, ConfigHash: request.Identity.ConfigHash,
			ExtractorVersions: request.Identity.ExtractorVersions, ResolverVersion: request.Identity.ResolverVersion},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "delta-write-set-full", CreatedAt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err != nil {
		t.Fatal(err)
	}
	materializer := &graphview.Materializer{Store: builder.Store, Catalog: catalog,
		Leases: graphview.NewLeaseManager(), Logger: builder.Logger}
	view, err := materializer.MaterializeRefView(ctx, claim.Desire.Authority.GraphID, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	return deltaWriteSetFixture{
		builder: builder, request: request, baseClaim: claim, baseID: id,
		// Exactly the base the daemon hands BuildClaimedDedicatedDelta —
		// dedicated_base_advance.go:230.
		base: commitLayerBase{Reader: view.Reader, facts: newAncestryRefFacts(builder.Store, view)},
		git:  git,
	}
}

// advance writes the edited tree, commits it, reserves a delta over the base
// and builds it through the production entrypoint.
func (f deltaWriteSetFixture) advance(t *testing.T, tree map[string]string) (int64, BuildReport) {
	t.Helper()
	ctx := context.Background()
	deltaWriteSetWriteTree(t, f.request.RootPath, tree)
	f.git("add", "-A")
	f.git("-c", "user.name=Delta Test", "-c", "user.email=delta@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "-qm", "ten-file edit")
	target := f.git("rev-parse", "HEAD^{tree}")

	catalog := f.builder.Store.Catalog()
	p, _, err := catalog.DedicatedBasePublication(ctx, f.baseClaim.Desire.Authority.GraphID)
	if err != nil {
		t.Fatal(err)
	}
	identity := f.baseClaim.Desire.Identity
	identity.TreeOID = target
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: f.baseClaim.Desire.Authority, ExpectedDesiredEpoch: p.Desire.Epoch, Identity: identity,
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, ExpectedActiveGenerationID: f.baseID,
		AttemptToken:     fmt.Sprintf("delta-write-set-attempt-%d", desire.Epoch),
		BaseGenerationID: f.baseID, LowerViewFingerprint: fmt.Sprintf("test-full-lower-%d", f.baseID), CreatedAt: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, report, err := f.builder.BuildClaimedDedicatedDelta(ctx, ClaimedDedicatedDeltaRequest{
		Claim: claim, Base: f.base, BaseTreeOID: f.request.Identity.TreeOID,
		RepoDir: f.request.RootPath, RootPath: f.request.RootPath,
		WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID,
	})
	if err != nil {
		t.Fatalf("BuildClaimedDedicatedDelta: %v", err)
	}
	return id, report
}

func deltaWriteSetFn(graphPath, name string) *graph.Node {
	return &graph.Node{
		ID: graphPath + "::" + name, Kind: graph.KindFunction, Name: name,
		FilePath: graphPath, RepoPrefix: builderRepoPrefix,
	}
}
