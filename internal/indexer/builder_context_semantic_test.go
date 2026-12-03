package indexer

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// builderSemanticTreeA: caller.go calls Compute and Extra (core.go) and Helper
// (helper.go).
func builderSemanticTreeA() map[string]string {
	return map[string]string{
		"core.go": `package fixture

type Options struct{}

func Compute(o Options) {
}

func Extra() {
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
	Extra()
}
`,
	}
}

// builderSemanticTreeReshaped changes Compute's signature and keeps every
// symbol, so caller.go — whose bytes do not change — is re-derived as a
// dependent of the change.
func builderSemanticTreeReshaped() map[string]string {
	tree := builderSemanticTreeA()
	tree["core.go"] = strings.Replace(tree["core.go"], "func Compute(o Options) {", "func Compute(o Options, n int) {", 1)
	return tree
}

// builderSemanticTreeRenamed also renames Extra, so caller.go's call to it no
// longer resolves and its re-derivation genuinely differs from below.
func builderSemanticTreeRenamed() map[string]string {
	tree := builderSemanticTreeReshaped()
	tree["core.go"] = strings.Replace(tree["core.go"], "func Extra() {", "func ExtraRenamed() {", 1)
	return tree
}

// builderSemanticRun is one commit layer from tree A to treeB over a base in
// which a compiler-grade provider confirmed all three of Run's calls, added a
// reference to Helper the AST pass does not derive, and annotated Run.
func builderSemanticRun(t *testing.T, treeB map[string]string) (graph.Reader, BuildReport) {
	t.Helper()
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
	builderWriteTree(t, repoDir, treeB)
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	targetTree := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	targetCommit := builderGit(t, repoDir, "rev-parse", "HEAD")
	builderIndex(t, store, dirA)

	callerPath := builderRepoPrefix + "/caller.go"
	run := callerPath + "::Run"
	persister, ok := graph.Store(store).(graph.EdgeMetaBatchPersister)
	if !ok {
		t.Fatal("the store cannot persist a confirmed edge")
	}
	var confirmed []*graph.Edge
	for _, e := range store.GetOutEdges(run) {
		if e.Kind == graph.EdgeCalls {
			c := *e
			semantic.ConfirmEdge(&c, "scip-test")
			confirmed = append(confirmed, &c)
		}
	}
	if len(confirmed) != 3 {
		t.Fatalf("the base has %d of Run's three calls; the fixture proves nothing", len(confirmed))
	}
	persister.PersistEdgeAttributesBatch(confirmed)
	addedRef := semantic.NewSemanticEdge(run, builderRepoPrefix+"/helper.go::Helper", graph.EdgeReferences, callerPath, 5, "scip-test")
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
	if !slices.Contains(report.ClosurePaths, "caller.go") {
		t.Fatalf("caller.go is not in the closure %v; the fixture proves nothing", report.ClosurePaths)
	}
	return builderComposed(t, store, generationID), report
}

// builderRunOrigins maps "<kind> <target>" to the origin of Run's edge.
func builderRunOrigins(reader graph.Reader) map[string]string {
	origins := map[string]string{}
	for _, e := range reader.GetOutEdges(builderRepoPrefix + "/caller.go::Run") {
		origins[string(e.Kind)+" "+e.To] = e.Origin
	}
	return origins
}

// TestContextFileKeepsTheProviderEdgesOfTheLayerBelow: a context file whose
// only disagreement with the layer below is what a semantic provider wrote
// there is served from below, provider edges and annotation included.
//
// A generation re-derives its context files with the AST tier alone, so a
// file the base holds with a compiler's confirmations and additions never
// compared equal, kept its claim, and its AST-only payload hid them: on a C#
// repository indexed with a compiler-made index, a worktree that added a
// parameter to one method answered who-calls for every file calling it from
// guesses. Compute's signature changes here but Compute still exists, so the
// provider's call into it still describes this tree.
func TestContextFileKeepsTheProviderEdgesOfTheLayerBelow(t *testing.T) {
	composed, report := builderSemanticRun(t, builderSemanticTreeReshaped())
	callerPath := builderRepoPrefix + "/caller.go"
	if slices.Contains(report.ContextRetainedPaths, callerPath) {
		t.Fatalf("caller.go kept its claim although only the provider's edges differ: retained=%v", report.ContextRetainedPaths)
	}
	origins := builderRunOrigins(composed)
	for _, target := range []string{"core.go::Compute", "core.go::Extra", "helper.go::Helper"} {
		if got := origins["calls "+builderRepoPrefix+"/"+target]; got != graph.OriginLSPResolved {
			t.Errorf("Run's call to %s is %q, want the provider's lsp_resolved", target, got)
		}
	}
	if got := origins["references "+builderRepoPrefix+"/helper.go::Helper"]; got != graph.OriginLSPResolved {
		t.Errorf("the provider's reference to Helper is %q, want lsp_resolved", got)
	}
	if got := composed.GetNode(callerPath + "::Run"); got == nil || got.Meta["semantic_type"] != "func()" {
		t.Errorf("the composed view lost the provider's annotation on Run: %+v", got)
	}
}

// TestRetainedContextFileKeepsProviderEdgesThatStillHold: a context file whose
// re-derivation genuinely differs — it calls a function the change renamed —
// keeps its claim, and takes over from below what a provider said about every
// symbol the change left in place. The call to the renamed function is not
// taken over: the provider's edge names a symbol this tree no longer has.
func TestRetainedContextFileKeepsProviderEdgesThatStillHold(t *testing.T) {
	composed, report := builderSemanticRun(t, builderSemanticTreeRenamed())
	callerPath := builderRepoPrefix + "/caller.go"
	if !slices.Contains(report.ContextRetainedPaths, callerPath) {
		t.Fatalf("caller.go is not a retained context file (withheld %v, retained %v); the fixture proves nothing",
			report.ContextPaths, report.ContextRetainedPaths)
	}
	origins := builderRunOrigins(composed)
	for _, target := range []string{"core.go::Compute", "helper.go::Helper"} {
		if got := origins["calls "+builderRepoPrefix+"/"+target]; got != graph.OriginLSPResolved {
			t.Errorf("Run's call to %s is %q, want the provider's lsp_resolved", target, got)
		}
	}
	if got := origins["references "+builderRepoPrefix+"/helper.go::Helper"]; got != graph.OriginLSPResolved {
		t.Errorf("the provider's reference to Helper is %q, want lsp_resolved", got)
	}
	if got, ok := origins["calls "+builderRepoPrefix+"/core.go::Extra"]; ok {
		t.Errorf("Run still calls the renamed Extra (origin %q): the provider's edge was carried past the change", got)
	}
	if got := composed.GetNode(callerPath + "::Run"); got == nil || got.Meta["semantic_type"] != "func()" {
		t.Errorf("the composed view lost the provider's annotation on Run: %+v", got)
	}
}

// TestProviderEdgeIntoTheChangeNeedsItsTargetToSurvive pins the boundary of
// the rule: a provider edge into a changed file is kept while the symbol it
// names still exists in the generation, and not once the change removed or
// renamed it — then what the provider said describes the layer below only.
func TestProviderEdgeIntoTheChangeNeedsItsTargetToSurvive(t *testing.T) {
	compute := builderRepoPrefix + "/core.go::Compute"
	changed := map[string]struct{}{builderRepoPrefix + "/core.go": {}}
	edge := semantic.NewSemanticEdge(builderRepoPrefix+"/caller.go::Run", compute,
		graph.EdgeCalls, builderRepoPrefix+"/caller.go", 4, "scip-test")
	if builderSemanticEdgeBelow(edge, changed, map[string]struct{}{}) {
		t.Fatal("a provider edge to a symbol the change removed was excused")
	}
	if !builderSemanticEdgeBelow(edge, changed, map[string]struct{}{compute: {}}) {
		t.Fatal("a provider edge to a symbol the change kept was not excused")
	}
	if !builderSemanticEdgeBelow(edge, map[string]struct{}{}, nil) {
		t.Fatal("a provider edge outside the change was not excused")
	}
	plain := &graph.Edge{From: edge.From, To: edge.To, Kind: edge.Kind, FilePath: edge.FilePath, Line: edge.Line}
	if builderSemanticEdgeBelow(plain, map[string]struct{}{}, nil) {
		t.Fatal("an edge no provider wrote was excused")
	}
}
