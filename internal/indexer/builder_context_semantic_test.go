package indexer

import (
	"context"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// builderSemanticTreeA: caller.go calls Compute (core.go) and Helper
// (helper.go).
func builderSemanticTreeA() map[string]string {
	return map[string]string{
		"core.go": `package fixture

type Options struct{}

func Compute(o Options) {
}
`,
		"helper.go": `package fixture

func Helper() {
}
`,
		"caller.go": `package fixture

func Run() {
	Compute(Options{})
	Helper()
}
`,
	}
}

// builderSemanticTreeB reshapes Compute's signature, so caller.go — whose
// bytes do not change — is re-derived as a dependent of the change.
func builderSemanticTreeB() map[string]string {
	tree := builderSemanticTreeA()
	tree["core.go"] = `package fixture

type Options struct{}

func Compute(o Options, n int) {
}
`
	return tree
}

// TestRetainedContextFileKeepsProviderEdgesOutsideTheChange: a context file
// re-derived because it uses a reshaped symbol keeps, from the layer below,
// what a semantic provider said there about everything the change did not
// touch.
//
// A generation re-derives a context file with the AST tier alone. A file that
// disagreed with below kept its claim with that AST-only payload, which hid
// every provider edge recorded at the file: on a C# repository indexed with a
// compiler-made index, a worktree's change to one method made every file
// calling it answer who-calls for ALL its other calls from guesses.
//
// Here caller.go calls Compute (reshaped) and Helper (untouched). In the base
// a provider confirmed both calls, added a reference to Helper the AST pass
// does not derive, and annotated Run. The composed view must serve the
// provider's Helper edges and annotation, and the AST spelling of the call
// into the change.
func TestRetainedContextFileKeepsProviderEdgesOutsideTheChange(t *testing.T) {
	store := builderOpenStore(t, "base")
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	builderWriteTree(t, repoDir, builderSemanticTreeA())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	baseTree := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	dirA := builderTempDir(t, "checkout-a")
	builderWriteTree(t, dirA, builderSemanticTreeA())
	builderWriteTree(t, repoDir, builderSemanticTreeB())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	targetTree := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	targetCommit := builderGit(t, repoDir, "rev-parse", "HEAD")
	builderIndex(t, store, dirA)

	callerPath := builderRepoPrefix + "/caller.go"
	run := callerPath + "::Run"
	compute := builderRepoPrefix + "/core.go::Compute"
	helper := builderRepoPrefix + "/helper.go::Helper"

	// What a compiler-grade provider leaves in the base.
	persister, ok := graph.Store(store).(graph.EdgeMetaBatchPersister)
	if !ok {
		t.Fatal("the store cannot persist a confirmed edge")
	}
	var confirmed []*graph.Edge
	for _, e := range store.GetOutEdges(run) {
		if e.Kind == graph.EdgeCalls && (e.To == compute || e.To == helper) {
			c := *e
			semantic.ConfirmEdge(&c, "scip-test")
			confirmed = append(confirmed, &c)
		}
	}
	if len(confirmed) != 2 {
		t.Fatalf("the base has %d of Run's two calls; the fixture proves nothing", len(confirmed))
	}
	persister.PersistEdgeAttributesBatch(confirmed)
	addedRef := semantic.NewSemanticEdge(run, helper, graph.EdgeReferences, callerPath, 5, "scip-test")
	runNode := *store.GetNode(run)
	semantic.EnrichNodeMeta(&runNode, "semantic_type", "func()", "scip-test")
	store.AddBatch([]*graph.Node{&runNode}, []*graph.Edge{addedRef})

	generationID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "layer-" + targetTree,
			CheckoutID: "checkout-fixture", ProvenanceCommitOID: targetCommit,
		},
		Base: store, RepoDir: repoDir, BaseTreeOID: baseTree, TargetTreeOID: targetTree,
		RootPath: dirA, RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	if !slices.Contains(report.ContextRetainedPaths, callerPath) {
		t.Fatalf("caller.go is not a retained context file (closure %v, withheld %v, retained %v); the fixture proves nothing",
			report.ClosurePaths, report.ContextPaths, report.ContextRetainedPaths)
	}

	composed := builderComposed(t, store, generationID)
	origins := map[string]string{}
	for _, e := range composed.GetOutEdges(run) {
		origins[string(e.Kind)+" "+e.To] = e.Origin
	}
	if got := origins["calls "+helper]; got != graph.OriginLSPResolved {
		t.Errorf("Run's call to the untouched Helper is %q, want the provider's lsp_resolved", got)
	}
	if got := origins["references "+helper]; got != graph.OriginLSPResolved {
		t.Errorf("the provider's reference to Helper is %q, want lsp_resolved", got)
	}
	if got, ok := origins["calls "+compute]; !ok || got == graph.OriginLSPResolved {
		t.Errorf("Run's call into the reshaped Compute is %q (present=%v), want the pass's own AST-tier edge", got, ok)
	}
	if got := composed.GetNode(run); got == nil || got.Meta["semantic_type"] != "func()" {
		t.Errorf("the composed view lost the provider's annotation on Run: %+v", got)
	}
}

// TestProviderEdgeIntoTheChangeIsNotExcused pins the boundary of the rule:
// what a provider said about a changed file describes the layer below, not
// the generation's tree.
func TestProviderEdgeIntoTheChangeIsNotExcused(t *testing.T) {
	changed := map[string]struct{}{builderRepoPrefix + "/core.go": {}}
	edge := semantic.NewSemanticEdge(builderRepoPrefix+"/caller.go::Run", builderRepoPrefix+"/core.go::Compute",
		graph.EdgeCalls, builderRepoPrefix+"/caller.go", 4, "scip-test")
	if builderSemanticEdgeBelow(edge, changed) {
		t.Fatal("a provider edge into a changed file was excused")
	}
	if !builderSemanticEdgeBelow(edge, map[string]struct{}{}) {
		t.Fatal("a provider edge outside the change was not excused")
	}
	plain := &graph.Edge{From: edge.From, To: edge.To, Kind: edge.Kind, FilePath: edge.FilePath, Line: edge.Line}
	if builderSemanticEdgeBelow(plain, map[string]struct{}{}) {
		t.Fatal("an edge no provider wrote was excused")
	}
}
