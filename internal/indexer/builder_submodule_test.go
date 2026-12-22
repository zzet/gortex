//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
)

// Submodule content in committed-content generations.
//
// Generation zero indexes a checkout's working tree, which holds every
// initialized submodule's files. A dedicated base, commit layer or dedicated
// delta is built from committed trees; these tests pin that such generations
// hold the same submodule files (mounted from the submodule's own repository)
// and say so honestly when they cannot.

const submoduleTestSymbol = "SubmoduleOnlySymbol"

// submoduleTestGit runs git with an isolated configuration that also allows
// local file:// submodule clones.
func submoduleTestGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "protocol.file.allow=always", "-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, privateGitIdentityEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newSubmoduleTestRepo creates a standalone repository holding one Go file
// with submoduleTestSymbol, and returns its directory.
func newSubmoduleTestRepo(t testing.TB) string {
	t.Helper()
	dir := builderTempDir(t, "submodule-origin")
	if err := os.WriteFile(filepath.Join(dir, "sub.go"),
		[]byte("package sub\n\nfunc "+submoduleTestSymbol+"() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	submoduleTestGit(t, dir, "init", "-q")
	submoduleTestGit(t, dir, "add", "-A")
	submoduleTestGit(t, dir, "commit", "-qm", "sub")
	return dir
}

// claimedSubmoduleFixture commits change into the private dedicated fixture's
// repository, points the fixture at the resulting tree, and claims its base.
func claimedSubmoduleFixture(t *testing.T, change func(root string)) (*SparseGenerationBuilder, dedicatedBuilderFixtureRequest, store_sqlite.DedicatedBaseBuildClaim) {
	t.Helper()
	builder, request, _ := privateDedicatedBuilderFixture(t)
	change(request.RootPath)
	submoduleTestGit(t, request.RootPath, "commit", "-qm", "submodule change")
	request.Identity.TreeOID = submoduleTestGit(t, request.RootPath, "rev-parse", "HEAD^{tree}")
	request.Identity.ProvenanceCommitOID = submoduleTestGit(t, request.RootPath, "rev-parse", "HEAD")
	ctx := context.Background()
	catalog := builder.Store.Catalog()
	checkout, found, err := catalog.GetCheckout(ctx, request.Identity.CheckoutID)
	if err != nil || !found {
		t.Fatalf("fixture checkout: found=%v err=%v", found, err)
	}
	checkout.HeadTree, checkout.HeadCommit = request.Identity.TreeOID, request.Identity.ProvenanceCommitOID
	if err := catalog.UpsertCheckout(ctx, checkout); err != nil {
		t.Fatal(err)
	}
	return builder, request, privateClaimDedicatedBase(t, builder, request)
}

func producerRow(t *testing.T, handle *store_sqlite.Store, capability graphview.CapabilityID) store_sqlite.ProducerCompleteness {
	t.Helper()
	rows, err := handle.ProducerStates()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Producer == string(capability) {
			return row
		}
	}
	t.Fatalf("no producer row for %s", capability)
	return store_sqlite.ProducerCompleteness{}
}

// The reported bug: a dedicated base — the root every linked-worktree view
// composes on — held no submodule files, so worktree views silently lost every
// submodule symbol while generation zero still had them.
func TestClaimedDedicatedBaseMountsSubmodules(t *testing.T) {
	origin := newSubmoduleTestRepo(t)
	builder, request, claim := claimedSubmoduleFixture(t, func(root string) {
		submoduleTestGit(t, root, "submodule", "add", "-q", origin, "lib/sub")
	})
	ctx := context.Background()
	id, _, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	handle := builder.Store.AtGeneration(id)
	if handle.GetNode(request.RepoPrefix+"/lib/sub/sub.go::"+submoduleTestSymbol) == nil {
		t.Fatal("the dedicated base holds no symbol from the submodule")
	}
	if handle.GetNode(request.RepoPrefix+"/base.go::Committed") == nil {
		t.Fatal("the dedicated base lost the superproject's own symbols")
	}
	for _, capability := range []graphview.CapabilityID{graphview.CapSourceSnapshot, graphview.CapSyntaxGraph, graphview.CapSearchSymbols} {
		if row := producerRow(t, handle, capability); row.State != store_sqlite.ProducerStateComplete {
			t.Errorf("%s = %s (%s), want complete", capability, row.State, row.Reason)
		}
	}
}

// A gitlink no local repository can serve is not published as an empty
// directory: the base is built, and its file-derived capabilities say which
// submodule they lack.
func TestClaimedDedicatedBaseDeclaresUnavailableSubmodule(t *testing.T) {
	const missingCommit = "1111111111111111111111111111111111111111"
	builder, request, claim := claimedSubmoduleFixture(t, func(root string) {
		submoduleTestGit(t, root, "update-index", "--add", "--cacheinfo", "160000,"+missingCommit+",vendor/missing")
	})
	ctx := context.Background()
	id, _, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID,
	})
	if err != nil {
		t.Fatalf("an unavailable submodule must not fail the base: %v", err)
	}
	handle := builder.Store.AtGeneration(id)
	if handle.GetNode(request.RepoPrefix+"/base.go::Committed") == nil {
		t.Fatal("the dedicated base lost the superproject's own symbols")
	}
	for _, capability := range []graphview.CapabilityID{
		graphview.CapSourceSnapshot, graphview.CapSyntaxGraph, graphview.CapSearchSymbols, graphview.CapSearchContent,
	} {
		row := producerRow(t, handle, capability)
		if row.State != store_sqlite.ProducerStateIncomplete || !strings.Contains(row.Reason, "vendor/missing@"+missingCommit[:12]) {
			t.Errorf("%s = %s (%q), want incomplete naming vendor/missing", capability, row.State, row.Reason)
		}
	}
	if row := producerRow(t, handle, graphview.CapResolutionLocal); row.State != store_sqlite.ProducerStateComplete {
		t.Errorf("an unrelated capability was narrowed: %s = %s", graphview.CapResolutionLocal, row.State)
	}
}

// A commit layer across a submodule bump carries the files the bump changed
// (#1458 made it skip the gitlink; it now expands it), read out of the
// submodule's repository rather than the working tree.
func TestCommitLayerExpandsSubmoduleBump(t *testing.T) {
	builderIsolateGit(t)
	origin := newSubmoduleTestRepo(t)
	repoDir := builderTempDir(t, "repo")
	submoduleTestGit(t, repoDir, "init", "-q")
	builderWriteTree(t, repoDir, map[string]string{"a.go": "package a\n\nfunc A() {}\n"})
	submoduleTestGit(t, repoDir, "add", "-A")
	submoduleTestGit(t, repoDir, "commit", "-qm", "a")
	submoduleTestGit(t, repoDir, "submodule", "add", "-q", origin, "lib/sub")
	submoduleTestGit(t, repoDir, "commit", "-qm", "add submodule")
	treeA := submoduleTestGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, repoDir)
	if store.GetNode(builderRepoPrefix+"/lib/sub/sub.go::"+submoduleTestSymbol) == nil {
		t.Fatal("precondition: generation zero indexes the initialized submodule")
	}

	sub := filepath.Join(repoDir, "lib", "sub")
	if err := os.WriteFile(filepath.Join(sub, "added.go"), []byte("package sub\n\nfunc AddedInBump() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	submoduleTestGit(t, sub, "add", "-A")
	submoduleTestGit(t, sub, "commit", "-qm", "sub: add")
	submoduleTestGit(t, repoDir, "commit", "-qam", "bump submodule")
	treeB := submoduleTestGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	commitB := submoduleTestGit(t, repoDir, "rev-parse", "HEAD")
	// The working tree must not be what the layer reads: change it after the
	// commit.
	if err := os.WriteFile(filepath.Join(sub, "added.go"), []byte("package sub\n\nfunc WorkingTreeOnly() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	id, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "layer-" + treeB,
			CheckoutID: "checkout-fixture", ProvenanceCommitOID: commitB,
		},
		Base: store, RepoDir: repoDir, BaseTreeOID: treeA, TargetTreeOID: treeB, RootPath: repoDir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer across a submodule bump: %v", err)
	}
	if !slices.Contains(report.IndexedPaths, "lib/sub/added.go") {
		t.Fatalf("the layer's file set %v misses the file the bump added", report.IndexedPaths)
	}
	handle := store.AtGeneration(id)
	if handle.GetNode(builderRepoPrefix+"/lib/sub/added.go::AddedInBump") == nil {
		t.Error("the committed symbol the bump added is not in the layer")
	}
	if handle.GetNode(builderRepoPrefix+"/lib/sub/added.go::WorkingTreeOnly") != nil {
		t.Error("the layer read the working tree instead of the committed submodule")
	}
}

// An edit inside an initialized submodule reaches the working-tree layer:
// the dirty sample expands the submodule into its own files
// (gitstate/submodule_status.go), so the layer re-derives them like any other
// edited file instead of skipping the opaque gitlink.
func TestDirtyLayerIndexesSubmoduleEdits(t *testing.T) {
	builderIsolateGit(t)
	origin := newSubmoduleTestRepo(t)
	repoDir := builderTempDir(t, "checkout")
	submoduleTestGit(t, repoDir, "init", "-q")
	builderWriteTree(t, repoDir, map[string]string{"a.go": "package a\n\nfunc A() {}\n"})
	submoduleTestGit(t, repoDir, "add", "-A")
	submoduleTestGit(t, repoDir, "commit", "-qm", "a")
	submoduleTestGit(t, repoDir, "submodule", "add", "-q", origin, "lib/sub")
	submoduleTestGit(t, repoDir, "commit", "-qm", "add submodule")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, repoDir)

	sub := filepath.Join(repoDir, "lib", "sub")
	builderWriteFile(t, sub, "sub.go", "package sub\n\nfunc "+submoduleTestSymbol+"() int { return 2 }\n\nfunc EditedInSubmodule() {}\n")
	builderWriteFile(t, sub, "fresh.go", "package sub\n\nfunc UntrackedInSubmodule() {}\n")

	id, report, err := builderNewBuilder(store).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
		Identity: builderDirtyIdentity(), Base: store, CheckoutRoot: repoDir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildDirtyLayer: %v", err)
	}
	for _, p := range []string{"lib/sub/sub.go", "lib/sub/fresh.go"} {
		if !slices.Contains(report.IndexedPaths, p) {
			t.Errorf("the working-tree layer's file set %v misses %s", report.IndexedPaths, p)
		}
	}
	handle := store.AtGeneration(id)
	for _, id := range []string{
		builderRepoPrefix + "/lib/sub/sub.go::EditedInSubmodule",
		builderRepoPrefix + "/lib/sub/fresh.go::UntrackedInSubmodule",
	} {
		if handle.GetNode(id) == nil {
			t.Errorf("the working-tree layer lacks %s", id)
		}
	}
}

// A base advance that bumps a submodule is compared file by file against the
// checkout, like any other content.
func TestBaseTreeDeltaExpandsSubmoduleBump(t *testing.T) {
	builderIsolateGit(t)
	origin := newSubmoduleTestRepo(t)
	repoDir := builderTempDir(t, "repo")
	submoduleTestGit(t, repoDir, "init", "-q")
	submoduleTestGit(t, repoDir, "submodule", "add", "-q", origin, "lib/sub")
	submoduleTestGit(t, repoDir, "commit", "-qm", "add submodule")
	treeA := submoduleTestGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	sub := filepath.Join(repoDir, "lib", "sub")
	if err := os.WriteFile(filepath.Join(sub, "sub.go"), []byte("package sub\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	submoduleTestGit(t, sub, "commit", "-qam", "sub: change")
	submoduleTestGit(t, repoDir, "commit", "-qam", "bump")
	treeB := submoduleTestGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	delta, err := baseTreeDelta(context.Background(), repoDir, treeA, treeB)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Paths) != 1 || delta.Paths[0].Path != "lib/sub/sub.go" || delta.Paths[0].OldBlob == "" || delta.Paths[0].NewBlob == "" {
		t.Fatalf("delta = %+v, want one modified lib/sub/sub.go with both blob ids", delta.Paths)
	}
	// The checkout holds the new content, so its blob id matches NewBlob.
	got, present, err := workingBlobID(repoDir, "lib/sub/sub.go", delta.Paths[0].NewBlob)
	if err != nil || !present || got != delta.Paths[0].NewBlob {
		t.Fatalf("working blob = %q present=%v err=%v, want %q", got, present, err, delta.Paths[0].NewBlob)
	}
}

// A previously mounted submodule whose local repository is gone before its
// gitlink is removed cannot be listed on the base side of the diff. The commit
// layer still deletes what the base generation holds under it, read from the
// base's own inventory, so the target does not inherit stale descendants.
func TestCommitLayerRemovesUnavailableSubmoduleFromBaseInventory(t *testing.T) {
	builderIsolateGit(t)
	origin := newSubmoduleTestRepo(t)
	repoDir := builderTempDir(t, "repo")
	submoduleTestGit(t, repoDir, "init", "-q")
	builderWriteTree(t, repoDir, map[string]string{"a.go": "package a\n\nfunc A() {}\n"})
	submoduleTestGit(t, repoDir, "add", "-A")
	submoduleTestGit(t, repoDir, "commit", "-qm", "a")
	submoduleTestGit(t, repoDir, "submodule", "add", "-q", origin, "lib/sub")
	submoduleTestGit(t, repoDir, "commit", "-qm", "add submodule")
	treeA := submoduleTestGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, repoDir)
	if store.GetNode(builderRepoPrefix+"/lib/sub/sub.go::"+submoduleTestSymbol) == nil {
		t.Fatal("precondition: generation zero indexes the initialized submodule")
	}

	// Remove the gitlink, and with it every local repository of the submodule.
	submoduleTestGit(t, repoDir, "rm", "-q", "lib/sub")
	submoduleTestGit(t, repoDir, "commit", "-qm", "remove submodule")
	if err := os.RemoveAll(filepath.Join(repoDir, ".git", "modules", "lib", "sub")); err != nil {
		t.Fatal(err)
	}
	treeB := submoduleTestGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	commitB := submoduleTestGit(t, repoDir, "rev-parse", "HEAD")
	ctx := context.Background()

	diff, err := source.DiffTreesDetailed(ctx, repoDir, treeA, treeB, source.WithSubmodules(repoDir))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(diff.UnresolvedBase, []string{"lib/sub"}) {
		t.Fatalf("unresolved base gitlinks = %v, want [lib/sub]", diff.UnresolvedBase)
	}
	for _, change := range diff.Changes {
		if strings.HasPrefix(change.Path, "lib/sub/") {
			t.Fatalf("git listed the unavailable submodule's files after all: %+v", change)
		}
	}

	changes, err := diffTreeChangesOver(ctx, store, builderRepoPrefix, repoDir, treeA, treeB, source.WithSubmodules(repoDir))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(changes, LayerPathChange{Path: "lib/sub/sub.go", Kind: LayerPathDeleted}) {
		t.Fatalf("change set %+v does not delete the base's lib/sub/sub.go", changes)
	}

	_, report, err := builderNewBuilder(store).BuildCommitLayer(ctx, CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "layer-" + treeB,
			CheckoutID: "checkout-fixture", ProvenanceCommitOID: commitB,
		},
		Base: store, RepoDir: repoDir, BaseTreeOID: treeA, TargetTreeOID: treeB, RootPath: repoDir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer over a removed, unavailable submodule: %v", err)
	}
	if report.DeletedFiles < 1 || report.DeleteMasks < 1 {
		t.Fatalf("the layer deleted %d files with %d masks, want the stale lib/sub/sub.go removed", report.DeletedFiles, report.DeleteMasks)
	}
}

// A submodule bump rewrites a file that stays in the checkout's text corpus,
// so only the submodule-expanded tree delta tells the retained searcher to
// re-read it. A gitlink-blind delta would patch nothing and keep serving the
// old postings.
func TestCheckoutSearcherPatchesSubmoduleBump(t *testing.T) {
	origin := newSubmoduleTestRepo(t)
	f := newCoordinatorFixtureWithSetup(t, builderTreeA(), func(t testing.TB, primary string) {
		submoduleTestGit(t, primary, "submodule", "add", "-q", origin, "lib/sub")
	}, builderIndex)
	submoduleTestGit(t, f.worktree, "submodule", "update", "-q", "--init")
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	ctx := t.Context()

	// A steady uncommitted edit keeps a working-tree layer routed throughout.
	builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() {\n\t// steady edit\n}\n")
	coordinatorReconcile(t, c)
	before := f.route()
	searcher, err := c.textSearcher(ctx)
	if err != nil {
		t.Fatalf("build the checkout searcher: %v", err)
	}
	if got := searcher.Grep(submoduleTestSymbol, 0); len(got) != 1 || got[0].Path != "lib/sub/sub.go" {
		t.Fatalf("initial corpus: matches for the submodule symbol = %v, want lib/sub/sub.go", got)
	}

	sub := filepath.Join(f.worktree, "lib", "sub")
	builderWriteFile(t, sub, "sub.go", "package sub\n\nfunc BumpedInSubmodule() {}\n")
	submoduleTestGit(t, sub, "commit", "-qam", "sub: change")
	submoduleTestGit(t, f.worktree, "add", "lib/sub")
	submoduleTestGit(t, f.worktree, "commit", "-qm", "bump")
	coordinatorReconcile(t, c)
	if after := f.route(); after.CommitGenerationID == before.CommitGenerationID || after.DirtyGenerationID <= 0 {
		t.Fatalf("the bump did not move the commit route under a working-tree layer: %+v -> %+v", before, after)
	}

	searcher, err = c.textSearcher(ctx)
	if err != nil {
		t.Fatalf("patch the checkout searcher: %v", err)
	}
	if stats := c.textSearchStats(); stats.Last != "patch" {
		t.Fatalf("the bump rebuilt the searcher instead of patching it: %+v", stats)
	}
	if got := searcher.Grep("BumpedInSubmodule", 0); len(got) != 1 || got[0].Path != "lib/sub/sub.go" {
		t.Errorf("matches for the bumped submodule's new symbol = %v, want lib/sub/sub.go", got)
	}
}
