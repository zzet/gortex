//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/gitstate"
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

// `git rm` of a submodule that is not committed yet: git reports the gitlink
// alone and the directory is gone, so the files the committed layer holds under
// it are masked from that layer's own inventory.
func TestDirtyLayerMasksStagedSubmoduleRemoval(t *testing.T) {
	builderIsolateGit(t)
	origin := newSubmoduleTestRepo(t)
	repoDir := builderTempDir(t, "checkout")
	submoduleTestGit(t, repoDir, "init", "-q")
	builderWriteTree(t, repoDir, map[string]string{"a.go": "package a\n\nfunc A() {}\n", "lib/subway.go": "package lib\n"})
	submoduleTestGit(t, repoDir, "add", "-A")
	submoduleTestGit(t, repoDir, "commit", "-qm", "a")
	submoduleTestGit(t, repoDir, "submodule", "add", "-q", origin, "lib/sub")
	submoduleTestGit(t, repoDir, "commit", "-qm", "add submodule")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, repoDir)
	build := func() map[string]store_sqlite.OwnershipMode {
		t.Helper()
		id, _, err := builderNewBuilder(store).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
			Identity: builderDirtyIdentity(), Base: store, CheckoutRoot: repoDir,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		if err != nil {
			t.Fatalf("BuildDirtyLayer: %v", err)
		}
		rows, err := store.AtGeneration(id).FileMasksContext(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		masks := map[string]store_sqlite.OwnershipMode{}
		for _, row := range rows {
			masks[strings.TrimPrefix(row.FilePath, builderRepoPrefix+"/")] = row.Mode
		}
		return masks
	}

	// Leaving the files in place is not a removal: the checkout still holds
	// what the layer below does.
	submoduleTestGit(t, repoDir, "rm", "-q", "--cached", "lib/sub")
	snap, err := gitstate.SampleDirty(context.Background(), repoDir)
	if err != nil {
		t.Fatal(err)
	}
	target, err := source.NewFilesystemSource(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	gone := goneSubmodules(snap)
	if !slices.Equal(gone, []string{"lib/sub"}) {
		t.Fatalf("gone submodules = %v, want lib/sub", gone)
	}
	if files, err := goneSubmoduleFiles(context.Background(), store, builderRepoPrefix, gone, nil, target); err != nil || len(files) != 0 {
		t.Errorf("files still on disk were listed as gone: %v, %v", files, err)
	}
	submoduleTestGit(t, repoDir, "reset", "-q", "--hard")

	submoduleTestGit(t, repoDir, "rm", "-q", "lib/sub")
	masks := build()
	if masks["lib/sub/sub.go"] != store_sqlite.OwnershipDelete {
		t.Errorf("masks %v do not delete lib/sub/sub.go", masks)
	}
	if _, claimed := masks["lib/subway.go"]; claimed {
		t.Errorf("a sibling sharing the submodule's name prefix was claimed: %v", masks)
	}
}

const deepInSubmodule = "package pkg\n\nfunc DeepInSubmodule() {}\n"

// submoduleCoordinator is a coordinator over a linked worktree whose
// submodule lib/sub, holding sub.go, other.go and pkg/deep.go, is initialized.
func submoduleCoordinator(t *testing.T) (*coordinatorFixture, *CheckoutCoordinator, string) {
	t.Helper()
	origin := newSubmoduleTestRepo(t)
	builderWriteFile(t, origin, "other.go", "package sub\n\nfunc OtherInSubmodule() {}\n")
	if err := os.Mkdir(filepath.Join(origin, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, origin, "pkg/deep.go", deepInSubmodule)
	submoduleTestGit(t, origin, "add", "-A")
	submoduleTestGit(t, origin, "commit", "-qm", "other")
	f := newCoordinatorFixtureWithSetup(t, builderTreeA(), func(t testing.TB, primary string) {
		submoduleTestGit(t, primary, "submodule", "add", "-q", origin, "lib/sub")
	}, builderIndex)
	submoduleTestGit(t, f.worktree, "submodule", "update", "-q", "--init")
	return f, f.coordinator(t, CheckoutCoordinatorConfig{}), filepath.Join(f.worktree, "lib", "sub")
}

// routedHolds reports whether the coordinator's routed view, its whole
// working-tree chain included, holds a node.
func routedHolds(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator, id string) bool {
	t.Helper()
	top := f.route().DirtyGenerationID
	if top <= 0 {
		t.Fatalf("no working-tree layer is routed: %+v", f.route())
	}
	reader, release, err := c.generationLayerReader(t.Context(), top)
	if err != nil {
		t.Fatal(err)
	}
	if release != nil {
		defer release()
	}
	return reader.GetNode(builderRepoPrefix+"/"+id) != nil
}

// Removing a submodule, and undoing that, over a working tree that already has
// a layer: neither may be planned as a one-path delta of the gitlink.
func TestCheckoutViewFollowsStagedSubmoduleRemovalAndUndo(t *testing.T) {
	f, c, _ := submoduleCoordinator(t)
	const symbol = "lib/sub/sub.go::" + submoduleTestSymbol
	builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() { /* steady */ }\n")
	coordinatorReconcile(t, c)
	if !routedHolds(t, f, c, symbol) {
		t.Fatal("precondition: the view holds the submodule")
	}
	submoduleTestGit(t, f.worktree, "rm", "-q", "lib/sub")
	coordinatorReconcile(t, c)
	if routedHolds(t, f, c, symbol) {
		t.Error("the view still holds a file of the removed submodule")
	}
	// An unrelated edit chains over the removal and keeps it.
	builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() { /* edited */ }\n")
	coordinatorReconcile(t, c)
	if routedHolds(t, f, c, symbol) {
		t.Error("the removed submodule came back with an unrelated edit")
	}
	submoduleTestGit(t, f.worktree, "reset", "-q", "HEAD", "--", "lib/sub", ".gitmodules")
	submoduleTestGit(t, f.worktree, "checkout", "-q", "--", ".gitmodules", "lib/sub")
	submoduleTestGit(t, f.worktree, "submodule", "update", "-q", "--init")
	coordinatorReconcile(t, c)
	if !routedHolds(t, f, c, symbol) {
		t.Error("the restored submodule's files are missing from the view")
	}
}

// A submodule directory removed by hand touches nothing but the gitlink
// (`git rm` also edits .gitmodules, which sends the build direct on its own), so
// this is the state a one-path delta would be planned for.
func TestCheckoutViewFollowsSubmoduleDirectoryRemovalAndRestore(t *testing.T) {
	f, c, sub := submoduleCoordinator(t)
	const symbol = "lib/sub/sub.go::" + submoduleTestSymbol
	builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() { /* steady */ }\n")
	coordinatorReconcile(t, c)
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	coordinatorReconcile(t, c)
	if routedHolds(t, f, c, symbol) {
		t.Error("the view still holds a file of the removed submodule directory")
	}
	submoduleTestGit(t, f.worktree, "submodule", "update", "-q", "--init")
	coordinatorReconcile(t, c)
	if !routedHolds(t, f, c, symbol) {
		t.Error("the restored submodule's files are missing from the view")
	}
}

// Undoing one of two changes inside a submodule: the file is back at the commit
// the superproject pins, which the superproject's own tree cannot say. A file
// deleted in a subdirectory and put back leaves the gitlink's own entry
// untouched, so a delta planned from that tree's "not held" would drop it.
func TestCheckoutViewKeepsSubmoduleFileAfterPartialUndo(t *testing.T) {
	f, c, sub := submoduleCoordinator(t)
	const deep = "lib/sub/pkg/deep.go::DeepInSubmodule"
	builderWriteFile(t, sub, "other.go", "package sub\n\nfunc EditedOther() {}\n")
	if err := os.Remove(filepath.Join(sub, "pkg", "deep.go")); err != nil {
		t.Fatal(err)
	}
	coordinatorReconcile(t, c)
	if routedHolds(t, f, c, deep) {
		t.Fatal("precondition: the view follows the deletion inside the submodule")
	}
	builderWriteFile(t, sub, "pkg/deep.go", deepInSubmodule)
	coordinatorReconcile(t, c)
	if !routedHolds(t, f, c, deep) {
		t.Error("the restored submodule file is missing from the view")
	}
	if !routedHolds(t, f, c, "lib/sub/other.go::EditedOther") {
		t.Error("the other submodule edit was lost")
	}
}

// Generation zero covers a submodule only if it was initialized when it was
// indexed. Initializing it later moves neither HEAD nor the status, so only a
// positive check of its files keeps the copy from publishing without them.
func TestClaimedDedicatedBaseCopyNeedsSubmoduleCoverage(t *testing.T) {
	for _, tc := range []struct {
		name string
		late bool
	}{
		{"initialized before indexing", false},
		{"initialized after indexing", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := newSubmoduleTestRepo(t)
			builder, request, claim := claimedSubmoduleFixture(t, func(root string) {
				submoduleTestGit(t, root, "submodule", "add", "-q", origin, "lib/sub")
			})
			core, logs := observer.New(zap.InfoLevel)
			builder.Logger = zap.New(core)
			if tc.late {
				submoduleTestGit(t, request.RootPath, "submodule", "deinit", "-q", "-f", "lib/sub")
			}
			indexGenerationZero(t, builder, request)
			if tc.late {
				submoduleTestGit(t, request.RootPath, "submodule", "update", "-q", "--init")
			}
			id, _ := buildClaimedBaseWithReport(t, builder, ClaimedDedicatedBaseRequest{
				Claim: claim, RootPath: request.RootPath, WorkspaceID: request.WorkspaceID,
				ProjectID: request.ProjectID, CopySource: &copyProbe{store: builder.Store},
			})
			route, reason := claimedRoute(t, logs)
			if (route == "copy_generation_zero") != !tc.late {
				t.Errorf("route = %q (%s)", route, reason)
			}
			if tc.late && !strings.Contains(reason, "lacks files of a submodule") {
				t.Errorf("reason = %q, want the submodule coverage refusal", reason)
			}
			if builder.Store.AtGeneration(id).GetNode(request.RepoPrefix+"/lib/sub/sub.go::"+submoduleTestSymbol) == nil {
				t.Error("the published base lacks the submodule's symbol")
			}
		})
	}
}

// A base advance that removes a submodule whose repository is gone cannot list
// the files it removes. The delta is refused, and the checkout's layers are
// rebuilt over the new base instead of carried over.
func TestBaseAdvanceOverUnavailableSubmoduleRebuilds(t *testing.T) {
	f, c, _ := submoduleCoordinator(t)
	builderWriteFile(t, f.worktree, "island.go", "package fixture\n\nfunc Island() { /* steady */ }\n")
	coordinatorReconcile(t, c)

	submoduleTestGit(t, f.primary, "rm", "-q", "lib/sub")
	submoduleTestGit(t, f.primary, "commit", "-qm", "remove submodule")
	newTree := submoduleTestGit(t, f.primary, "rev-parse", "HEAD^{tree}")
	// Every local repository of the submodule: the primary's, the worktree's.
	common := filepath.Join(f.primary, ".git")
	worktreeGitDir := submoduleTestGit(t, f.worktree, "rev-parse", "--absolute-git-dir")
	submoduleTestGit(t, f.worktree, "submodule", "deinit", "-q", "-f", "lib/sub")
	for _, dir := range []string{common, worktreeGitDir} {
		if err := os.RemoveAll(filepath.Join(dir, "modules")); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := baseTreeDelta(context.Background(), f.worktree, f.treeA, newTree); !errors.Is(err, errBaseDeltaUnresolved) {
		t.Fatalf("baseTreeDelta err = %v, want errBaseDeltaUnresolved", err)
	}

	builderIndex(t, f.store, f.primary)
	f.movePrimaryHead(t, newTree)
	// Unused, the checkout only notes the advance; its next use applies it.
	if out := coordinatorReconcile(t, c); !out.RebaseDeferred {
		t.Fatalf("the advance was not noted: %+v", out)
	}
	c.PrioritizeSelection()
	out := coordinatorReconcile(t, c)
	if !out.Recomposed || out.Propagation != nil || out.DirtyReparented || !out.DirtyBuilt {
		t.Fatalf("the advance was not applied by a rebuild: %+v", out)
	}
	if routedHolds(t, f, c, "lib/sub/sub.go::"+submoduleTestSymbol) {
		t.Error("the view still holds a file of the unavailable submodule")
	}
}
