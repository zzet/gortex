//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// The sparse-generation acceptance fixture.
//
// Two committed states of one repository, indexed two ways. The reference is a
// plain whole index of the second state. The subject is the first state's
// corpus with a commit layer built by the production builder composed on top.
// Everything a graph.Reader answers is compared between them: a sparse
// generation is only correct if no reader can tell it from the flat index of
// the tree it describes.
//
// The fixture is shaped so the closure has to do real work. core.go's function
// is renamed AND its signature changed, and caller.go — which is not in the
// diff at all — calls it. Without the reverse half of the closure, caller.go
// would keep the base layer's edge into the old identity while the flat index
// has it parked on an unresolved stub. helper.go is the forward half: core.go
// calls into it, so the generation must carry it or core.go's own call would
// fail to bind. island.go is touched by neither and must keep showing through
// from the base layer, which is what makes the generation sparse.

// --- fixture plumbing ---------------------------------------------------

// Reusing immutable schema bytes must not turn a reopen into a reset or leak
// one fixture's writes into a later fixture cloned from the same template.
func TestBuilderStoreTemplatePreservesReopenedDataAndPrivateCopies(t *testing.T) {
	repoDir := builderTempDir(t, "repo")
	builderWriteTree(t, repoDir, map[string]string{
		"keep.go": "package fixture\nfunc Keep() {}\n",
	})
	path := filepath.Join(t.TempDir(), "reopen.sqlite")
	first := builderOpenStoreAt(t, path)
	t.Cleanup(func() { _ = first.Close() })
	builderIndex(t, first, repoDir)
	const keepID = builderRepoPrefix + "/keep.go::Keep"
	if first.GetNode(keepID) == nil {
		t.Fatal("fixture index did not persist Keep")
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close the first store: %v", err)
	}

	reopened := builderOpenStoreAt(t, path)
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.GetNode(keepID) == nil {
		t.Fatal("opening an existing store discarded its indexed data")
	}

	independent := builderOpenStore(t, "independent")
	if independent.GetNode(keepID) != nil {
		t.Fatal("a fresh template copy inherited another store's writes")
	}
	builderWriteTree(t, repoDir, map[string]string{
		"other.go": "package fixture\nfunc Other() {}\n",
	})
	builderIndex(t, independent, repoDir)
	const otherID = builderRepoPrefix + "/other.go::Other"
	if independent.GetNode(otherID) == nil {
		t.Fatal("independent store did not persist Other")
	}
	if reopened.GetNode(keepID) == nil || reopened.GetNode(otherID) != nil {
		t.Fatal("writing a private template copy changed the reopened store")
	}
}

// --- the differential ---------------------------------------------------

// builderSortedIDs is one node list's identity set, sorted and with the
// duplicates left in: a doubled row has to survive to this list to be caught.
func builderSortedIDs(nodes []*graph.Node) []string {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n != nil {
			ids = append(ids, n.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// --- acceptance 1: the commit layer -------------------------------------

func TestCommitLayerComposesLikeAFlatIndex(t *testing.T) {
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")

	builderWriteTree(t, repoDir, builderTreeA())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	treeA := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	dirA := builderTempDir(t, "checkout-a")
	builderWriteTree(t, dirA, builderTreeA())

	builderWriteTree(t, repoDir, builderTreeB())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	treeB := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	commitB := builderGit(t, repoDir, "rev-parse", "HEAD")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dirA)

	generationID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind:           "dedicated_graph",
			GraphID:             "graph-fixture",
			LayerID:             "layer-" + treeB,
			CheckoutID:          "checkout-fixture",
			ProvenanceCommitOID: commitB,
		},
		Base:          store,
		RepoDir:       repoDir,
		BaseTreeOID:   treeA,
		TargetTreeOID: treeB,
		RootPath:      dirA,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}

	// The generation has to be sparse and the closure has to have fired, or
	// agreeing with the flat index would prove nothing about either.
	if report.ClosureTruncated {
		t.Fatalf("closure truncated at %d in a six-file fixture", report.ClosureCap)
	}
	for _, want := range []string{"caller.go", "helper.go"} {
		if !slices.Contains(report.ClosurePaths, want) {
			t.Fatalf("closure %v does not carry %s", report.ClosurePaths, want)
		}
	}
	if slices.Contains(report.IndexedPaths, "island.go") {
		t.Fatalf("island.go is in the generation's file set %v — the build is not sparse", report.IndexedPaths)
	}
	if report.DeleteMasks != 2 {
		t.Fatalf("delete masks = %d, want gone.go and oldname.go", report.DeleteMasks)
	}
	// Every identity in this fixture lives in a file, so the file masks reach
	// all of it and neither pathless claim has anything to say. A tombstone
	// here would mean the masks missed something.
	if report.UnmaskedPayloadNodes != 0 || report.NodeTombstones != 0 {
		t.Fatalf("%d payload nodes live at no path in a fixture that has none",
			report.UnmaskedPayloadNodes)
	}
	if report.ContestedEdgeSources != 0 {
		t.Fatalf("%d edge sources were replaced while the corpus still held edges from them",
			report.ContestedEdgeSources)
	}

	flat := builderOpenStore(t, "flat")
	dirB := builderTempDir(t, "checkout-b")
	builderWriteTree(t, dirB, builderTreeB())
	builderIndex(t, flat, dirB)

	composed := builderComposed(t, store, generationID)
	// The layer has to be doing work, or agreeing with the flat index would
	// prove nothing about it. Node counts can coincide, so the identities are
	// what is compared.
	if corpus := builderNodeIDs(store.AtGeneration(0)); slices.Equal(corpus, builderNodeIDs(composed)) {
		t.Fatalf("the composed view carries the corpus's identities verbatim — the layer changed nothing")
	}
	if n := composed.GetNode(builderRepoPrefix + "/gone.go::Gone"); n != nil {
		t.Errorf("a deleted file's symbol survived the layer: %s", builderRenderNode(n))
	}
	if n := composed.GetNode(builderRepoPrefix + "/island.go::Island"); n == nil {
		t.Error("island.go is masked by no generation and must show through from the corpus")
	}
	builderAssertReadersAgree(t, composed, flat)
	builderAssertMasksValidate(t, store, generationID)
}

// --- acceptance 2: edges recorded outside the generation's files ---------

// builderReverseFlowTreeA is the smallest tree where one symbol's outgoing
// edges are recorded in more than one file.
//
// A tail call makes the callee's Result flow into the caller, and the resolver
// records that flow at the CALLER's file while its source is the callee. So
// helper.go::Helper has two outgoing value flows — alpha.go's and core.go's —
// and neither one lives in helper.go.
func builderReverseFlowTreeA() map[string]string {
	return map[string]string{
		"types.go": `package fixture

type Options struct{}

type Result struct{}
`,
		"helper.go": `package fixture

func Helper(o Options) Result {
	return Result{}
}
`,
		"alpha.go": `package fixture

func Alpha(o Options) Result {
	return Helper(o)
}
`,
		"core.go": `package fixture

func Core(o Options) Result {
	return Helper(o)
}
`,
	}
}

func builderReverseFlowTreeB() map[string]string {
	tree := builderReverseFlowTreeA()
	tree["core.go"] = `package fixture

func Core(o Options) Result {
	// revision 1
	return Helper(o)
}
`
	return tree
}

// TestCommitLayerKeepsEdgesRecordedOutsideItsFiles pins whose edge a generation
// replaces: the file the edge was RECORDED in, not the file its source lives
// in.
//
// Only core.go changes, so the closure carries helper.go — core.go resolves
// into it — and stops there: alpha.go is a dependent of helper.go, not of a
// seed, and one hop does not reach it. The generation therefore claims
// helper.go and re-derives every edge helper.go holds, which does not include
// alpha.go's value flow out of Helper. A layer that read its claim on
// helper.go as a claim on Helper's whole adjacency would hide that base row
// and put nothing back, and the flat index of the same tree still has it.
func TestCommitLayerKeepsEdgesRecordedOutsideItsFiles(t *testing.T) {
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")

	builderWriteTree(t, repoDir, builderReverseFlowTreeA())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	treeA := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	dirA := builderTempDir(t, "checkout-a")
	builderWriteTree(t, dirA, builderReverseFlowTreeA())

	builderWriteTree(t, repoDir, builderReverseFlowTreeB())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	treeB := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	commitB := builderGit(t, repoDir, "rev-parse", "HEAD")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dirA)

	generationID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind:           "dedicated_graph",
			GraphID:             "graph-fixture",
			LayerID:             "layer-" + treeB,
			CheckoutID:          "checkout-fixture",
			ProvenanceCommitOID: commitB,
		},
		Base:          store,
		RepoDir:       repoDir,
		BaseTreeOID:   treeA,
		TargetTreeOID: treeB,
		RootPath:      dirA,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	// The case only bites while the generation claims the callee's file and
	// not the untouched caller's.
	if !slices.Contains(report.ClosurePaths, "helper.go") {
		t.Fatalf("closure %v does not carry helper.go — core.go's callee must be re-derived", report.ClosurePaths)
	}
	if slices.Contains(report.IndexedPaths, "alpha.go") {
		t.Fatalf("alpha.go is in the generation's file set %v — the untouched caller must stay below",
			report.IndexedPaths)
	}

	flat := builderOpenStore(t, "flat")
	dirB := builderTempDir(t, "checkout-b")
	builderWriteTree(t, dirB, builderReverseFlowTreeB())
	builderIndex(t, flat, dirB)

	composed := builderComposed(t, store, generationID)
	helper := builderRepoPrefix + "/helper.go::Helper"
	alphaFlow := builderRenderEdges(flat.GetOutEdges(helper))
	if len(alphaFlow) == 0 {
		t.Fatal("the flat index records no edge out of Helper — the fixture no longer produces a reverse flow")
	}
	builderSameStrings(t, "GetOutEdges("+helper+") lost a row recorded in an unclaimed file",
		builderRenderEdges(composed.GetOutEdges(helper)), alphaFlow)
	builderAssertReadersAgree(t, composed, flat)
	builderAssertMasksValidate(t, store, generationID)
}

// --- the pathless identities a file mask cannot reach --------------------

// TestSparseGenerationClaimsPathlessIdentities pins the one class of payload a
// file-granular mask cannot speak for: the resolver's repo-scoped stubs, whose
// ids carry no path component. The generation re-materialises them, so without
// an identity-level claim its copy would surface beside the one still showing
// through from the corpus.
//
// It also pins the reach of that claim, which now runs to every reader. The
// node tombstone and the edge-source marker settle the ones that answer by
// identity. The two that used to answer from the layer's FILE list alone —
// GetRepoNodes and the node counter — reach a pathless identity through the
// layer's detached-row set instead: NewGenerationLayer keeps every identity
// mask that has a carried row in this generation and whose path the layer does
// not cover (internal/graphview/generation_layer.go:197-215), GetRepoNodes
// appends them after filtering base (internal/graph/overlay.go:662-664) and
// nodeCountDelta prices exactly the same set once, netting off the base rows
// they hide (internal/graph/overlay.go:1010-1013, detachedBaseNodes at :1023-1062).
// The sibling pin for the same rule lives in the owning package and runs over a
// pathless id explicitly: TestGenerationLayerLegacyCarriedMaskStillOwnsOutgoing
// over "alpha::builtin::String"
// (internal/graphview/generation_layer_explicit_identity_test.go:151-179).
// So the assertions below are positive: the composed view's identity set is the
// flat index's, the builtin appears once, and the count is the distinct union.
func TestSparseGenerationClaimsPathlessIdentities(t *testing.T) {
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")

	// A builtin return type is all it takes: the resolver materialises one
	// repo-scoped `builtin` node for `int` and every signature binds to it.
	treeA := map[string]string{
		"core.go": `package fixture

func Compute() int {
	return 1
}
`,
		"caller.go": `package fixture

func Run() int {
	return Compute()
}
`,
	}
	treeB := map[string]string{
		"core.go": `package fixture

func Calculate() int {
	return 2
}
`,
		"caller.go": treeA["caller.go"],
	}

	builderWriteTree(t, repoDir, treeA)
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	treeAOID := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	dirA := builderTempDir(t, "checkout-a")
	builderWriteTree(t, dirA, treeA)

	builderWriteTree(t, repoDir, treeB)
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	treeBOID := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dirA)

	generationID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-fixture",
			LayerID: "layer-" + treeBOID, CheckoutID: "checkout-fixture",
		},
		Base:          store,
		RepoDir:       repoDir,
		BaseTreeOID:   treeAOID,
		TargetTreeOID: treeBOID,
		RootPath:      dirA,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	if report.UnmaskedPayloadNodes == 0 {
		t.Fatal("the fixture's builtin return type produces no pathless payload — it no longer tests anything")
	}
	if claims := report.NodeTombstones + report.NodeIdentityClaims; claims != report.UnmaskedPayloadNodes {
		t.Fatalf("identity claims = %d for %d pathless nodes; every one of them must be claimed",
			claims, report.UnmaskedPayloadNodes)
	}

	tombstones, err := store.AtGeneration(generationID).NodeTombstones()
	if err != nil {
		t.Fatalf("NodeTombstones: %v", err)
	}
	for _, id := range tombstones {
		if graph.IDFile(id) != "" && !graph.IsStub(id) {
			t.Errorf("tombstone %q names an identity that lives in a file — its file mask already replaces it", id)
		}
	}

	builtinID := builderRepoPrefix + "::builtin::go::type::int"
	claims, err := store.AtGeneration(generationID).NodeIdentityMasks()
	if err != nil {
		t.Fatalf("NodeIdentityMasks: %v", err)
	}
	if !slices.Contains(claims, store_sqlite.NodeIdentityMask{NodeID: builtinID, Kind: store_sqlite.NodeIdentityMaskReplace}) {
		t.Fatalf("identity claims %v do not replace the builtin the generation re-materialised", claims)
	}

	composed := builderComposed(t, store, generationID)
	if n := composed.GetNode(builtinID); n == nil {
		t.Fatal("the claimed builtin vanished from the composed view instead of being replaced")
	}
	if got := builderCountID(builderNodeIDs(composed), builtinID); got != 1 {
		t.Errorf("AllNodes carries the builtin %d times, want once", got)
	}
	if got := len(composed.FindNodesByName("int")); got != 1 {
		t.Errorf("FindNodesByName(int) returns %d nodes, want one", got)
	}

	// The two file-list readers, pinned positively against the reference half:
	// a plain whole index of the same tree.
	flat := builderOpenStore(t, "flat")
	dirB := builderTempDir(t, "checkout-b")
	builderWriteTree(t, dirB, treeB)
	builderIndex(t, flat, dirB)

	composedRepo := composed.GetRepoNodes(builderRepoPrefix)
	composedRepoIDs := builderSortedIDs(composedRepo)
	flatRepoIDs := builderSortedIDs(flat.GetRepoNodes(builderRepoPrefix))

	// The exact set, not a count: naming the identities is what makes a lost
	// row and a swapped one different failures.
	builderSameStrings(t, "GetRepoNodes disagrees with a flat index of the same tree",
		composedRepoIDs, flatRepoIDs)
	builderSameStrings(t, "GetRepoNodes is not the tree's identity set", composedRepoIDs, []string{
		builderRepoPrefix + "/caller.go",
		builderRepoPrefix + "/caller.go::Run",
		builderRepoPrefix + "/core.go",
		builderRepoPrefix + "/core.go::Calculate",
		builtinID,
	})
	// The pathless identity is unioned in exactly once — base's copy is hidden
	// by the identity claim, the layer's is appended by the detached-row set — and
	// no other identity is doubled either.
	if got := builderCountID(composedRepoIDs, builtinID); got != 1 {
		t.Errorf("GetRepoNodes carries the pathless builtin %d times, want once", got)
	}
	if got := slices.Compact(slices.Clone(composedRepoIDs)); len(got) != len(composedRepoIDs) {
		t.Errorf("GetRepoNodes repeats an identity: %v", composedRepoIDs)
	}
	// The row served for the pathless id is the one a flat index of the same
	// tree serves, field for field, boundary columns included: the layer's
	// re-materialised copy and a plain index's copy are both stamped with the
	// repository's workspace/project (builtin_stub_parity_test.go pins the
	// plain-index half).
	var servedBuiltin *graph.Node
	for _, n := range composedRepo {
		if n != nil && n.ID == builtinID {
			servedBuiltin = n
		}
	}
	if servedBuiltin == nil || servedBuiltin.WorkspaceID != builderRepoPrefix || servedBuiltin.ProjectID != builderRepoPrefix {
		t.Errorf("GetRepoNodes serves %+v for the claimed builtin — want the repository-stamped row "+
			"(workspace/project %q)", servedBuiltin, builderRepoPrefix)
	} else if got, want := builderRenderNode(servedBuiltin), builderRenderNode(flat.GetNode(builtinID)); got != want {
		t.Errorf("GetRepoNodes serves\n  %s\nfor the claimed builtin; the flat index serves\n  %s", got, want)
	}
	// Every reader on the composed view answers with the same identity set,
	// and the counter prices that set once.
	builderSameStrings(t, "AllNodes and GetRepoNodes disagree over the pathless identity",
		builderNodeIDs(composed), composedRepoIDs)
	if got, want := composed.NodeCount(), len(composedRepoIDs); got != want {
		t.Errorf("NodeCount = %d, the distinct composed identity set has %d", got, want)
	}
	if got, want := composed.NodeCount(), flat.NodeCount(); got != want {
		t.Errorf("NodeCount = %d against the flat index's %d", got, want)
	}

	// The claim reaches the composed view only. Base is still the corpus it
	// was indexed from: it answers with its own pathless copy and the symbol
	// the generation replaced, and has never heard of the generation's.
	base := store.AtGeneration(0)
	baseRepoIDs := builderSortedIDs(base.GetRepoNodes(builderRepoPrefix))
	builderSameStrings(t, "the base-only view moved when the layer was built", baseRepoIDs, []string{
		builderRepoPrefix + "/caller.go",
		builderRepoPrefix + "/caller.go::Run",
		builderRepoPrefix + "/core.go",
		builderRepoPrefix + "/core.go::Compute",
		builtinID,
	})
	if n := base.GetNode(builtinID); n == nil || n.WorkspaceID != builderRepoPrefix || n.ProjectID != builderRepoPrefix {
		t.Errorf("the base-only view serves %+v for the pathless id — want base's own repository-stamped copy", n)
	}
	if got, want := base.NodeCount(), len(baseRepoIDs); got != want {
		t.Errorf("base NodeCount = %d, its own identity set has %d", got, want)
	}
}

// TestCommitLayerRefusesANonOID pins the gate on the two values that go
// straight to a git subprocess. An abbreviation is refused along with the
// obvious junk: an abbreviated id is ambiguous, and a caller naming the tree a
// generation is built from must name exactly one.
func TestCommitLayerRefusesANonOID(t *testing.T) {
	const good = "0123456789abcdef0123456789abcdef01234567"
	for _, bad := range []string{
		"", "HEAD", "main", "0123456", strings.ToUpper(good),
		good[:39], good + "0", "--upload-pack=/bin/sh", "0123456789abcdef0123456789abcdef0123456g",
	} {
		if validGitOID(bad) {
			t.Errorf("validGitOID(%q) accepted a value that is not an object id", bad)
		}
	}
	if !validGitOID(good) || !validGitOID(good+good[:24]) {
		t.Error("validGitOID rejected a full sha-1 or sha-256 object id")
	}

	store := builderOpenStore(t, "base")
	_, _, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity:      GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture"},
		Base:          store,
		RepoDir:       t.TempDir(),
		BaseTreeOID:   good,
		TargetTreeOID: "HEAD",
		RepoPrefix:    builderRepoPrefix,
	})
	if !errors.Is(err, ErrInvalidTreeOID) {
		t.Fatalf("BuildCommitLayer accepted a ref where a tree id belongs: %v", err)
	}
}

// --- the truncated closure ----------------------------------------------

// TestSparseGenerationReportsATruncatedClosure pins the one completeness fact
// a sparse generation cannot fix and must therefore state: when the affected
// closure hits its cap, a dependent past the cut keeps reading the layer below
// and is stale against the content the generation carries.
//
// Silence here would be the failure mode. The generation still publishes — a
// partly-refreshed view is worth more than none — so the only thing standing
// between a caller and a wrong answer is the report and the narrowed
// local-resolution producer state.
func TestSparseGenerationReportsATruncatedClosure(t *testing.T) {
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	// Add a second caller of Compute alongside caller.go so the dependent class
	// has two candidates and truncates at the dependent cap of 1 while the
	// declared class keeps its own budget for helper.go.
	const secondCaller = "package fixture\n\nfunc RunAgain() {\n\tCompute(Options{})\n}\n"
	treeASrc := builderTreeA()
	treeASrc["caller2.go"] = secondCaller
	treeBSrc := builderTreeB()
	treeBSrc["caller2.go"] = secondCaller

	builderWriteTree(t, repoDir, treeASrc)
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	treeA := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	dirA := builderTempDir(t, "checkout-a")
	builderWriteTree(t, dirA, treeASrc)

	builderWriteTree(t, repoDir, treeBSrc)
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	treeB := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dirA)

	builder := builderNewBuilder(store)
	// core.go's change reaches two dependents (caller.go and caller2.go), so a
	// dependent cap of one has to cut the dependent class.
	builder.Config.AffectedByReresolveMax = 1

	generationID, report, err := builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-fixture",
			LayerID: "layer-" + treeB, CheckoutID: "checkout-fixture",
		},
		Base:          store,
		RepoDir:       repoDir,
		BaseTreeOID:   treeA,
		TargetTreeOID: treeB,
		RootPath:      dirA,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	if !report.ClosureTruncated || !report.ClosureDependentsTruncated {
		t.Fatalf("closure %v was not reported dependent-truncated at cap %d (dep=%v decl=%v)",
			report.ClosurePaths, report.ClosureCap, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
	if report.ClosureCap != 1 || len(report.ClosureDependentPaths) != 1 {
		t.Fatalf("closure dependent cap %d kept %d dependents (%v), want 1 and 1",
			report.ClosureCap, len(report.ClosureDependentPaths), report.ClosureDependentPaths)
	}

	states, err := store.AtGeneration(generationID).ProducerStates()
	if err != nil {
		t.Fatalf("ProducerStates: %v", err)
	}
	var local store_sqlite.ProducerCompleteness
	for _, row := range states {
		if row.Producer == string(graphview.CapResolutionLocal) {
			local = row
		}
	}
	if local.State != store_sqlite.ProducerStateIncomplete {
		t.Fatalf("local resolution is %q after a truncated closure, want incomplete", local.State)
	}
	if !strings.Contains(local.Reason, "truncated") {
		t.Fatalf("local resolution's reason %q does not say the closure was cut", local.Reason)
	}
}

// builderCountID counts how many times id appears in a sorted identity list.
func builderCountID(ids []string, id string) int {
	n := 0
	for _, candidate := range ids {
		if candidate == id {
			n++
		}
	}
	return n
}
