//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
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
	if builderSemanticEdgeBelow(edge, changed, map[string]*graph.Node{}) {
		t.Fatal("a provider edge to a symbol the change removed was excused")
	}
	if !builderSemanticEdgeBelow(edge, changed, map[string]*graph.Node{compute: {}}) {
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

// TestProviderCallThroughAResultNeedsTheResultToHold: a provider call whose
// receiver was typed through a callable's result is excused only while that
// callable, where the change touched it, still declares the same result.
func TestProviderCallThroughAResultNeedsTheResultToHold(t *testing.T) {
	service := builderRepoPrefix + "/Service.kt"
	next := service + "::Service.next"
	edge := semantic.NewSemanticEdge(builderRepoPrefix+"/Run.kt::chained", service+"::Worker.start",
		graph.EdgeCalls, builderRepoPrefix+"/Run.kt", 2, "kotlin-types")
	edge.Meta[graph.MetaReceiverResults] = map[string]any{next: "Worker"}
	returning := func(result string) *graph.Node {
		return &graph.Node{ID: next, FilePath: service, Meta: map[string]any{"return_type": result}}
	}
	changed := map[string]struct{}{service: {}}
	for _, tc := range []struct {
		name      string
		changed   map[string]struct{}
		survivors map[string]*graph.Node
		excused   bool
	}{
		{"the callable is outside the change", map[string]struct{}{}, nil, true},
		{"the change kept its result", changed, map[string]*graph.Node{next: returning("Worker"), service + "::Worker.start": {}}, true},
		{"the change kept a result only the type analysis stamps", changed, map[string]*graph.Node{next: returning(""), service + "::Worker.start": {}}, true},
		{"the change re-typed its result", changed, map[string]*graph.Node{next: returning("Other"), service + "::Worker.start": {}}, false},
		{"the change removed it", changed, map[string]*graph.Node{service + "::Worker.start": {}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := builderSemanticEdgeBelow(edge, tc.changed, tc.survivors); got != tc.excused {
				t.Errorf("excused = %t, want %t", got, tc.excused)
			}
		})
	}
}

// TestProviderRecheckedContextFileTakesNoBindingFromBelow: when the build's
// own provider re-checked a context file's language, its answer is the
// current one and nothing a provider recorded below is carried into the file.
//
// Make's return type changes from First to Second; caller.go is unchanged and
// both Run methods survive. The commit layer's type checker binds Use's call
// to Second.Run. Before this, the provider edge below — Use calls First.Run,
// both ends still in the tree — was carried in beside it, so who-calls
// First.Run named a caller that no longer calls it.
func TestProviderRecheckedContextFileTakesNoBindingFromBelow(t *testing.T) {
	for _, mode := range []string{"shadow", "direct"} {
		t.Run(mode, func(t *testing.T) {
			builderIsolateGit(t)
			t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
			t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			repo := builderTempDir(t, "rebinding")
			builderGit(t, repo, "init", "--initial-branch=main")
			tree := map[string]string{
				"go.mod":    "module example.com/rebinding\n\ngo 1.22\n",
				"types.go":  "package fixture\n\ntype First struct{}\n\nfunc (First) Run() int { return 1 }\n\ntype Second struct{}\n\nfunc (Second) Run() int { return 2 }\n\nfunc Make() First { return First{} }\n",
				"caller.go": "package fixture\n\nfunc Use() int {\n\treturn Make().Run()\n}\n",
			}
			builderWriteTree(t, repo, tree)
			builderGit(t, repo, "add", "-A")
			builderGit(t, repo, "commit", "-m", "base")
			baseTree := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
			store := builderOpenStore(t, "rebinding")
			manager := goTypesManager(t)
			builderIndexSemantic(manager)(t, store, repo)
			use := builderRepoPrefix + "/caller.go::Use"
			if !builderProviderCall(store, use, "First") {
				t.Fatalf("the base has no provider call from Use to First.Run (%v); the fixture proves nothing", builderUseRunCalls(store, use))
			}
			if mode == "shadow" {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
			}
			tree["types.go"] = strings.Replace(tree["types.go"], "func Make() First { return First{} }", "func Make() Second { return Second{} }", 1)
			builderWriteTree(t, repo, tree)
			builderGit(t, repo, "add", "-A")
			builderGit(t, repo, "commit", "-m", "target")
			target := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
			b := builderNewBuilder(store)
			b.Semantic = manager
			id, report, err := b.BuildCommitLayer(context.Background(), CommitLayerRequest{
				Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "rebinding", CheckoutID: "rebinding-checkout"},
				Base:     store, RepoDir: repo, RootPath: repo, BaseTreeOID: baseTree, TargetTreeOID: target,
				RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			})
			if err != nil {
				t.Fatalf("BuildCommitLayer: %v", err)
			}
			if !report.CommittedTypecheck.Ran {
				t.Fatalf("the commit layer's type checker did not run (%s); the fixture proves nothing", report.CommittedTypecheck.Reason)
			}
			got := builderUseRunCalls(builderComposed(t, store, id), use)
			if _, ok := got["Second"]; !ok {
				t.Errorf("Use does not call Second.Run after the change: %v", got)
			}
			if origin, ok := got["First"]; ok {
				t.Errorf("Use still calls First.Run (origin %q): the binding below was restored over the type checker's", origin)
			}
		})
	}
}

// builderBarrelRun indexes tree as the base, optionally has a provider confirm
// use's call to a.ts::run there, then builds a commit layer in which index.ts
// reads newIndex, and returns the composed view and the report.
func builderBarrelRun(t *testing.T, tree map[string]string, newIndex string, confirm bool) (graph.Reader, BuildReport) {
	t.Helper()
	builderIsolateGit(t)
	repo := builderTempDir(t, "barrel")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, tree)
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "base")
	baseTree := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
	store := builderOpenStore(t, "barrel")
	builderIndex(t, store, repo)

	use := builderRepoPrefix + "/caller.ts::use"
	if confirm {
		persister, ok := graph.Store(store).(graph.EdgeMetaBatchPersister)
		if !ok {
			t.Fatal("the store cannot persist a confirmed edge")
		}
		var confirmed []*graph.Edge
		for _, e := range store.GetOutEdges(use) {
			if e.Kind == graph.EdgeCalls && e.To == builderRepoPrefix+"/a.ts::run" {
				c := *e
				semantic.ConfirmEdge(&c, "scip-test")
				confirmed = append(confirmed, &c)
			}
		}
		if len(confirmed) != 1 {
			t.Fatalf("the base has no call from use to a.ts::run (%v); the fixture proves nothing", builderCallTargets(store, use))
		}
		persister.PersistEdgeAttributesBatch(confirmed)
	} else if _, ok := builderCallTargets(store, use)[builderRepoPrefix+"/a.ts::run"]; !ok {
		t.Fatalf("the base has no call from use to a.ts::run (%v); the fixture proves nothing", builderCallTargets(store, use))
	}

	changed := make(map[string]string, len(tree))
	for path, body := range tree {
		changed[path] = body
	}
	changed["index.ts"] = newIndex
	builderWriteTree(t, repo, changed)
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "target")
	target := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
	id, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "barrel", CheckoutID: "barrel-checkout"},
		Base:     store, RepoDir: repo, RootPath: repo, BaseTreeOID: baseTree, TargetTreeOID: target,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	if _, rechecked := providerRederivedLanguages(&report)["typescript"]; rechecked {
		t.Fatal("a provider re-checked TypeScript; the fixture proves nothing")
	}
	return builderComposed(t, store, id), report
}

// builderBarrelTree is a barrel index.ts re-exporting run from a.ts, beside
// b.ts declaring another run, and caller.ts calling run through the barrel.
func builderBarrelTree(index string) map[string]string {
	return map[string]string{
		"a.ts":      "export function run(): number {\n  return 1;\n}\n",
		"b.ts":      "export function run(): number {\n  return 2;\n}\n",
		"index.ts":  index,
		"caller.ts": "import { run } from './index';\n\nexport function use(): number {\n  return run();\n}\n",
	}
}

// TestBarrelRetargetDropsTheProviderBindingBelow: a TypeScript barrel changes
// its export of run from a.ts to b.ts, and both functions still exist. No
// provider of this build re-checks TypeScript, so what a provider said below
// may be carried into caller.ts, which the change re-derives as an importer of
// the barrel. The AST pass resolves use's call through the barrel to
// b.ts::run; the provider's edge below, use calls a.ts::run, has both ends in
// the tree, and before this it was carried in beside the AST's, so who-calls
// a.ts::run named a caller that no longer calls it.
func TestBarrelRetargetDropsTheProviderBindingBelow(t *testing.T) {
	composed, report := builderBarrelRun(t, builderBarrelTree("export { run } from './a';\n"), "export { run } from './b';\n", true)
	use := builderRepoPrefix + "/caller.ts::use"
	got := builderCallTargets(composed, use)
	if _, ok := got[builderRepoPrefix+"/b.ts::run"]; !ok {
		t.Fatalf("use does not call b.ts::run after the barrel moved (%v, retained %v); the fixture proves nothing",
			got, report.ContextRetainedPaths)
	}
	if origin, ok := got[builderRepoPrefix+"/a.ts::run"]; ok {
		t.Errorf("use still calls a.ts::run (origin %q): the provider's binding below was carried past the barrel's retarget", origin)
	}
}

// TestBarrelRetargetRederivesItsImporters: a barrel that re-exports run from
// another module keeps the name when it moves the re-export, so nothing it
// declares changed shape and its importers were not re-derived. caller.ts
// kept its binding to a.ts::run from the layer below, with no provider
// involved. Where a name comes from is now part of its shape, and an edit to
// a file with a wildcard re-export re-derives its importers.
func TestBarrelRetargetRederivesItsImporters(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"named", "export { run } from './a';\n", "export { run } from './b';\n"},
		{"aliased", "export { run as run } from './a';\n", "export { run as run } from './b';\n"},
		{"wildcard", "export * from './a';\n", "export * from './b';\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			composed, report := builderBarrelRun(t, builderBarrelTree(tc.before), tc.after, false)
			if !slices.Contains(report.ClosureDependentPaths, "caller.ts") {
				t.Errorf("caller.ts is not re-derived after the barrel moved run (dependents %v, closure %v)",
					report.ClosureDependentPaths, report.ClosurePaths)
			}
			got := builderCallTargets(composed, builderRepoPrefix+"/caller.ts::use")
			if _, ok := got[builderRepoPrefix+"/a.ts::run"]; ok {
				t.Errorf("use still calls a.ts::run after the barrel moved run to b.ts: %v", got)
			}
			if _, ok := got[builderRepoPrefix+"/b.ts::run"]; !ok {
				t.Errorf("use does not call b.ts::run after the barrel moved run to b.ts: %v", got)
			}
		})
	}
}

// TestReExportSourceIsPartOfTheShape: the shape of a re-exported name records
// where it comes from, resolved or not, so moving the re-export is a shape
// change for the sparse closure and for the incremental affected-by pass
// alike.
func TestReExportSourceIsPartOfTheShape(t *testing.T) {
	shape := func(source, to string) string {
		node := &graph.Node{ID: "repo/index.ts::run", Kind: graph.KindVariable, Name: "run",
			Meta: map[string]any{"reexport": true, "reexport_source": source}}
		edge := &graph.Edge{From: node.ID, To: to, Kind: graph.EdgeReExports, Meta: map[string]any{"reexport_original": "run"}}
		return symbolShapeFromAdjacency(node, symbolShapeAdjacency{outEdges: map[string][]*graph.Edge{node.ID: {edge}}})
	}
	if shape("./a", "unresolved::import::./a::run") != shape("./a", "repo/a.ts::run") {
		t.Error("resolving the re-export changed its shape")
	}
	if shape("./a", "repo/a.ts::run") == shape("./b", "repo/b.ts::run") {
		t.Error("moving the re-export to another module left its shape unchanged")
	}
}

// TestBarrelEditThatMovesNoBindingLeavesItsImportersAlone: an edit to a
// barrel of named re-exports that moves none of them does not re-derive its
// importers. (A barrel with a wildcard re-export always does; see
// builderWildcardReExportsMoved.)
func TestBarrelEditThatMovesNoBindingLeavesItsImportersAlone(t *testing.T) {
	exports := "export { run } from './a';\n"
	local := "\nfunction local(): number {\n  return %s;\n}\n"
	_, report := builderBarrelRun(t, builderBarrelTree(exports+fmt.Sprintf(local, "1")), exports+fmt.Sprintf(local, "2"), false)
	if slices.Contains(report.ClosureDependentPaths, "caller.ts") {
		t.Errorf("caller.ts is re-derived although the barrel moved no binding (dependents %v)", report.ClosureDependentPaths)
	}
}

// TestProviderEdgeYieldsOnlyToARebindingOfTheSameCall pins what counts as the
// current source contradicting a provider's edge below: the pass binds the
// same call (same caller, kind, line and called name) to another target that
// the layer below did not hold. Anything else leaves the provider's edge to be
// carried.
func TestProviderEdgeYieldsOnlyToARebindingOfTheSameCall(t *testing.T) {
	path := builderRepoPrefix + "/caller.ts"
	use := &graph.Node{ID: path + "::use", Kind: graph.KindFunction, Name: "use", FilePath: path, Language: "typescript"}
	runA, runB := builderRepoPrefix+"/a.ts::run", builderRepoPrefix+"/b.ts::run"
	below := semantic.NewSemanticEdge(use.ID, runA, graph.EdgeCalls, path, 4, "scip-test")
	call := func(to string, line int, origin string) *graph.Edge {
		return &graph.Edge{From: use.ID, To: to, Kind: graph.EdgeCalls, FilePath: path, Line: line, Origin: origin}
	}
	for _, tc := range []struct {
		name    string
		carried []*graph.Edge
		base    []*graph.Edge
		kept    bool
	}{
		{"the pass rebinds the call", []*graph.Edge{call(runB, 4, graph.OriginASTResolved)}, nil, false},
		{"the pass retargets a barrel without a stamp", []*graph.Edge{call(runB, 4, "")}, nil, false},
		{"the pass derives nothing there", nil, nil, true},
		{"the pass leaves the call unresolved", []*graph.Edge{call("unresolved::run", 4, graph.OriginASTResolved)}, nil, true},
		{"the pass only matches the name", []*graph.Edge{call(runB, 4, graph.OriginTextMatched)}, nil, true},
		{"another call on the same line", []*graph.Edge{call(builderRepoPrefix+"/b.ts::stop", 4, graph.OriginASTResolved)}, nil, true},
		{"the same name on another line", []*graph.Edge{call(runB, 5, graph.OriginASTResolved)}, nil, true},
		{"below already held the pass's binding beside it",
			[]*graph.Edge{call(runB, 4, graph.OriginASTInferred)}, []*graph.Edge{call(runB, 4, graph.OriginASTInferred)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := newBuilderPathPayload([]*graph.Node{use}, tc.carried, map[string]struct{}{path: {}})
			baseOut := map[string][]*graph.Edge{use.ID: append([]*graph.Edge{below}, tc.base...)}
			_, added, _ := payload.semanticCarryOver(path, []*graph.Node{use}, baseOut, nil, map[string]struct{}{})
			if got := slices.Contains(added, below); got != tc.kept {
				t.Errorf("carried the provider's call to a.ts::run = %t, want %t (added %v)", got, tc.kept, added)
			}
		})
	}
}

func TestGoUnstampedPlatformPickYieldsToProvider(t *testing.T) {
	path := builderRepoPrefix + "/caller.go"
	use := &graph.Node{ID: path + "::use", Kind: graph.KindFunction, Name: "use", FilePath: path, Language: "go"}
	below := semantic.NewSemanticEdge(use.ID, builderRepoPrefix+"/a_linux.go::run", graph.EdgeCalls, path, 4, "go-types")
	guess := &graph.Edge{From: use.ID, To: builderRepoPrefix + "/a_windows.go::run", Kind: graph.EdgeCalls, FilePath: path, Line: 4}
	payload := newBuilderPathPayload([]*graph.Node{use}, []*graph.Edge{guess}, map[string]struct{}{path: {}})
	replaced, added, _ := payload.semanticCarryOver(path, []*graph.Node{use}, map[string][]*graph.Edge{use.ID: {below}}, nil, map[string]struct{}{})
	if !slices.Contains(added, below) || !slices.Contains(replaced, guess) {
		t.Fatalf("expected provider binding to replace Go guess, added %v, replaced %v", added, replaced)
	}
}

// TestSameNameCallsOnOneLineKeepAnAmbiguousProviderBinding: edges carry no
// column, so `factory().run(); current.run()` gives two calls the same caller,
// kind, line and name. When the pass rebinds current.run from a.ts to b.ts, the
// provider's binding of factory().run, which the AST cannot resolve, is not the
// call that moved. A provider edge yields only when every binding below that
// the pass no longer derives at the site is accounted for by a rebinding;
// otherwise the site is ambiguous and the provider's edges are kept.
func TestSameNameCallsOnOneLineKeepAnAmbiguousProviderBinding(t *testing.T) {
	path := builderRepoPrefix + "/caller.ts"
	use := &graph.Node{ID: path + "::use", Kind: graph.KindFunction, Name: "use", FilePath: path, Language: "typescript"}
	runA, runB := builderRepoPrefix+"/a.ts::run", builderRepoPrefix+"/b.ts::run"
	runC, runD := builderRepoPrefix+"/c.ts::run", builderRepoPrefix+"/d.ts::run"
	factoryRun := builderRepoPrefix + "/factory.ts::Factory.run"
	provider := func(to string) *graph.Edge {
		return semantic.NewSemanticEdge(use.ID, to, graph.EdgeCalls, path, 4, "scip-test")
	}
	ast := func(to string) *graph.Edge {
		return &graph.Edge{From: use.ID, To: to, Kind: graph.EdgeCalls, FilePath: path, Line: 4, Origin: graph.OriginASTResolved}
	}
	factoryBelow, currentBelow := provider(factoryRun), provider(runA)
	providerC := provider(runC)
	for _, tc := range []struct {
		name    string
		base    []*graph.Edge
		carried []*graph.Edge
		kept    []*graph.Edge
		dropped []*graph.Edge
	}{
		{"the provider-only call beside an AST rebinding",
			[]*graph.Edge{factoryBelow, ast(runA)},
			[]*graph.Edge{ast(runB), ast("unresolved::run")},
			[]*graph.Edge{factoryBelow}, nil},
		{"both bindings below came from the provider",
			[]*graph.Edge{factoryBelow, currentBelow},
			[]*graph.Edge{ast(runB)},
			[]*graph.Edge{factoryBelow, currentBelow}, nil},
		{"both calls are rebound",
			[]*graph.Edge{currentBelow, providerC},
			[]*graph.Edge{ast(runB), ast(runD)},
			nil, []*graph.Edge{currentBelow, providerC}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := newBuilderPathPayload([]*graph.Node{use}, tc.carried, map[string]struct{}{path: {}})
			baseOut := map[string][]*graph.Edge{use.ID: tc.base}
			_, added, _ := payload.semanticCarryOver(path, []*graph.Node{use}, baseOut, nil, map[string]struct{}{})
			for _, edge := range tc.kept {
				if !slices.Contains(added, edge) {
					t.Errorf("dropped the provider's call to %s (added %v)", edge.To, added)
				}
			}
			for _, edge := range tc.dropped {
				if slices.Contains(added, edge) {
					t.Errorf("carried the provider's call to %s past its rebinding (added %v)", edge.To, added)
				}
			}
		})
	}
}

// builderUseRunCalls maps the receiver type of each Run method Use calls to
// the call's origin.
func builderUseRunCalls(reader graph.Reader, use string) map[string]string {
	out := map[string]string{}
	for _, e := range reader.GetOutEdges(use) {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		for _, receiver := range []string{"First", "Second"} {
			if strings.HasSuffix(e.To, receiver+".Run") {
				out[receiver] = e.Origin
			}
		}
	}
	return out
}

// builderProviderCall reports whether Use's call to receiver.Run carries a
// provider's mark.
func builderProviderCall(reader graph.Reader, use, receiver string) bool {
	for _, e := range reader.GetOutEdges(use) {
		if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, receiver+".Run") && e.Meta != nil {
			if source, _ := e.Meta["semantic_source"].(string); source != "" {
				return true
			}
		}
	}
	return false
}

// TestProviderAnnotatedNodeIgnoresCloneTransportKeys: a function large enough
// for clone detection carries its clone tokens in the generation's corpus,
// and the store the layer below reads from strips them. The comparison must
// not count that as a difference, and the row carried into a retained file
// keeps them beside the provider's annotation.
func TestProviderAnnotatedNodeIgnoresCloneTransportKeys(t *testing.T) {
	path := builderRepoPrefix + "/caller.go"
	carried := &graph.Node{ID: path + "::Run", Kind: graph.KindFunction, Name: "Run", FilePath: path, Language: "go",
		Meta: map[string]any{"clone_tokens": 120, "clone_shingles": []uint64{1, 2}, "receiver": ""}}
	below := &graph.Node{ID: carried.ID, Kind: carried.Kind, Name: carried.Name, FilePath: path, Language: "go",
		Meta: map[string]any{"receiver": "", "semantic_type": "func()", "semantic_source": "scip-test"}}
	if !builderNodeEquivalentBelow(carried, below) {
		t.Fatal("a provider-annotated node differing only in clone transport keys did not compare equal")
	}

	corpus := graph.New()
	corpus.AddBatch([]*graph.Node{carried}, nil)
	payload := newBuilderPathPayload(corpus.AllNodes(), nil, map[string]struct{}{path: {}})
	err := carrySemanticIntoRetained(t.Context(), corpus, payload, []string{path},
		map[string][]*graph.Node{path: {below}}, nil, nil, map[string]struct{}{})
	if err != nil {
		t.Fatalf("carrySemanticIntoRetained: %v", err)
	}
	got := corpus.GetNode(carried.ID)
	if got == nil || got.Meta["semantic_type"] != "func()" {
		t.Fatalf("the provider's annotation was not carried: %+v", got)
	}
	if got.Meta["clone_tokens"] != 120 {
		t.Errorf("the carried row lost its clone tokens: %+v", got.Meta)
	}
}

// TestProviderBelowAppliesOnlyToLanguagesNoProviderRechecked pins the rule in
// isolation: a provider edge below is carried into a retained file only while
// no provider of this build ran over the file's language.
func TestProviderBelowAppliesOnlyToLanguagesNoProviderRechecked(t *testing.T) {
	path := builderRepoPrefix + "/caller.go"
	use := &graph.Node{ID: path + "::Use", Kind: graph.KindFunction, Name: "Use", FilePath: path, Language: "go"}
	edge := semantic.NewSemanticEdge(use.ID, builderRepoPrefix+"/types.go::First.Run", graph.EdgeCalls, path, 4, "go-types")
	baseNodes := map[string][]*graph.Node{path: {use}}
	baseOut := map[string][]*graph.Edge{use.ID: {edge}}
	for _, tc := range []struct {
		name      string
		rederived map[string]struct{}
		carried   bool
	}{
		{"no provider ran", nil, true},
		{"another language's provider ran", map[string]struct{}{"csharp": {}}, true},
		{"this language's provider ran", map[string]struct{}{"go": {}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := newBuilderPathPayload([]*graph.Node{use}, nil, map[string]struct{}{path: {}})
			payload.rederived = tc.rederived
			_, added, _ := payload.semanticCarryOver(path, baseNodes[path], baseOut, nil, map[string]struct{}{})
			if got := len(added) == 1; got != tc.carried {
				t.Errorf("carried the provider edge below = %t, want %t", got, tc.carried)
			}
		})
	}
	report := &BuildReport{Enrichment: EnrichmentOutcome{Ran: []string{"typescript"}}}
	report.CommittedTypecheck.Preempted = true
	got := providerRederivedLanguages(report)
	if _, ok := got["typescript"]; !ok {
		t.Errorf("the enrichment's language is missing: %v", got)
	}
	if _, ok := got["go"]; !ok {
		t.Errorf("a type checker cut short may still have written bindings, but go is missing: %v", got)
	}
}

// builderResultTree is Kotlin in which chained calls start on what
// Service.next returns, beside a call of next itself and a call that does not
// go through it. Pool declares another next in the same file.
func builderResultTree() map[string]string {
	return map[string]string{
		"Service.kt": `class Worker {
    fun start() {}
    fun stop() {}
}

class Other {
    fun start() {}
}

class Service {
    fun next(): Worker { return Worker() }
}

class Pool {
    fun next(): Worker { return Worker() }
}
`,
		"Run.kt": `fun chained(s: Service, w: Worker) {
    s.next().start()
    w.stop()
}
`,
	}
}

// builderResultFixture is a tree in which caller calls start, at line, on
// what a callable in file returns.
type builderResultFixture struct {
	spec                *tstypes.LangSpec
	lang, file          string
	tree                func() map[string]string
	caller, start, line string
}

// builderKotlinResult is builderResultTree.
var builderKotlinResult = builderResultFixture{
	spec: tstypes.KotlinSpec(), lang: "kotlin", file: "Service.kt", tree: builderResultTree,
	caller: "Run.kt::chained", start: "Service.kt::Worker.start", line: "2",
}

// builderResultRun runs builderKotlinResult (see builderResultRunOn).
func builderResultRun(t *testing.T, edit func(string) string) (below, composed map[string]string, report BuildReport) {
	t.Helper()
	return builderResultRunOn(t, builderKotlinResult, edit)
}

// builderResultRunOn indexes fx's tree as the base with fx's type analysis,
// then builds a commit layer in which fx.file reads edit(fx.file) and no
// analysis runs, and returns the caller's calls below and in the composed
// view, each as "<target>@<line>" to its origin.
func builderResultRunOn(t *testing.T, fx builderResultFixture, edit func(string) string) (below, composed map[string]string, report BuildReport) {
	t.Helper()
	builderIsolateGit(t)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	tree := fx.tree()
	repo := builderTempDir(t, "result")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, tree)
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "base")
	baseTree := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
	store := builderOpenStore(t, "result")
	manager := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	manager.RegisterProvider(tstypes.NewProvider(fx.spec, zap.NewNop()))
	t.Cleanup(func() { _ = manager.Close() })
	builderIndexSemantic(manager)(t, store, repo)
	caller := builderRepoPrefix + "/" + fx.caller
	start := builderRepoPrefix + "/" + fx.start
	below = builderCallSites(store, caller)
	if below[start+"@"+fx.line] == "" {
		t.Fatalf("the base has no call from %s to %s (%v); the fixture proves nothing", fx.caller, fx.start, below)
	}

	tree[fx.file] = edit(tree[fx.file])
	builderWriteTree(t, repo, tree)
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "target")
	target := builderGit(t, repo, "rev-parse", "HEAD^{tree}")
	id, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "result", CheckoutID: "result-checkout"},
		Base:     store, RepoDir: repo, RootPath: repo, BaseTreeOID: baseTree, TargetTreeOID: target,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	if _, rechecked := providerRederivedLanguages(&report)[fx.lang]; rechecked {
		t.Fatalf("a provider re-checked %s; the fixture proves nothing", fx.lang)
	}
	return below, builderCallSites(builderComposed(t, store, id), caller), report
}

// builderCallSites maps "<target>@<line>" of each call that from makes to its
// origin.
func builderCallSites(reader graph.Reader, from string) map[string]string {
	out := map[string]string{}
	for _, e := range reader.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			out[fmt.Sprintf("%s@%d", e.To, e.Line)] = e.Origin
		}
	}
	return out
}

// TestCommitThatRetypesAResultDropsTheCallsThroughIt: a commit gives
// Service.next another result type, and Run.kt, which calls start on that
// result, is unchanged. The commit layer re-derives Run.kt, where no type
// analysis runs, so the call has no target, and before this the layer below's
// link to Worker.start was taken over: both of its ends still exist. The call
// is open now; the call of next itself and the call that does not go through
// it keep their links.
func TestCommitThatRetypesAResultDropsTheCallsThroughIt(t *testing.T) {
	below, composed, report := builderResultRun(t, func(service string) string {
		return strings.Replace(service, "class Service {\n    fun next(): Worker { return Worker() }",
			"class Service {\n    fun next(): Other { return Other() }", 1)
	})
	if !slices.Contains(report.ClosurePaths, "Run.kt") {
		t.Fatalf("Run.kt is not in the closure %v; the fixture proves nothing", report.ClosurePaths)
	}
	prefix := builderRepoPrefix + "/Service.kt::"
	if origin, ok := composed[prefix+"Worker.start@2"]; ok {
		t.Errorf("chained still calls Worker.start (origin %q) after next returns Other: %v", origin, composed)
	}
	if _, open := composed["unresolved::*.start@2"]; !open {
		t.Errorf("the call of start through next is not open: %v", composed)
	}
	for _, kept := range []string{prefix + "Service.next@2", prefix + "Worker.stop@3"} {
		if composed[kept] != below[kept] {
			t.Errorf("%s is %q, want %q as below: %v", kept, composed[kept], below[kept], composed)
		}
	}
}

// TestCommitThatKeepsAResultKeepsTheCallsThroughIt: a commit that changes
// something else than the result type of the callable a call went through
// leaves chained's links exactly as they were. Where the change makes Run.kt
// a dependent, the pass's own open stub of the call through next sits beside
// the link it takes over from below, with or without this rule, so only
// resolved links are compared.
func TestCommitThatKeepsAResultKeepsTheCallsThroughIt(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"a parameter", "fun next(): Worker { return Worker() }\n}\n\nclass Pool",
			"fun next(n: Int = 0): Worker { return Worker() }\n}\n\nclass Pool"},
		{"the body", "fun next(): Worker { return Worker() }\n}\n\nclass Pool",
			"fun next(): Worker { val w = Worker(); return w }\n}\n\nclass Pool"},
		{"another class's next", "class Pool {\n    fun next(): Worker { return Worker() }",
			"class Pool {\n    fun next(): Other { return Other() }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			below, composed, _ := builderResultRun(t, func(service string) string {
				if !strings.Contains(service, tc.from) {
					t.Fatalf("the fixture has no %q", tc.from)
				}
				return strings.Replace(service, tc.from, tc.to, 1)
			})
			maps.DeleteFunc(composed, func(site, _ string) bool { return strings.HasPrefix(site, "unresolved::") })
			if !maps.Equal(composed, below) {
				t.Errorf("chained's calls changed:\n below    %v\n composed %v", below, composed)
			}
		})
	}
}

// TestCommitThatKeepsADocResultKeepsTheCallsThroughIt: next has no native
// result type and gets Engine from its @return doc comment, which only the
// type analysis reads. The commit layer re-reads Service.php without it, so
// the surviving next has no return_type there. That says nothing about the
// result, so the call through next stays linked. Re-typing size, which Run.php
// also calls, makes Run.php a dependent, which is where the layer weighs the
// record against the surviving next.
func TestCommitThatKeepsADocResultKeepsTheCallsThroughIt(t *testing.T) {
	fx := builderResultFixture{
		spec: tstypes.PHPSpec(), lang: "php", file: "Service.php",
		tree: func() map[string]string {
			return map[string]string{
				"Service.php": `<?php
class Engine {
    public function start(): void {}
}

class Other {
    public function start(): void {}
}

class Service {
    /** @return Engine */
    public function next() { return new Engine(); }

    public function size(): Engine { return new Engine(); }
}
`,
				"Run.php": `<?php
class Run {
    public function chained(Service $s): void {
        $s->next()->start();
        $s->size();
    }
}
`,
			}
		},
		caller: "Run.php::Run.chained", start: "Service.php::Engine.start", line: "4",
	}
	const (
		body   = "public function next() { return new Engine(); }"
		result = "public function size(): Engine { return new Engine(); }"
	)
	for _, tc := range []struct {
		name      string
		edits     map[string]string
		dependent bool
	}{
		{"another method's result", map[string]string{result: "public function size(): Other { return new Other(); }"}, true},
		{"next's body and another method's result", map[string]string{
			body:   "public function next() { $e = new Engine(); return $e; }",
			result: "public function size(): Other { return new Other(); }",
		}, true},
		{"next's body", map[string]string{body: "public function next() { $e = new Engine(); return $e; }"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			below, composed, report := builderResultRunOn(t, fx, func(service string) string {
				for from, to := range tc.edits {
					if !strings.Contains(service, from) {
						t.Fatalf("the fixture has no %q", from)
					}
					service = strings.Replace(service, from, to, 1)
				}
				return service
			})
			if got := slices.Contains(report.ClosurePaths, "Run.php"); got != tc.dependent {
				t.Fatalf("Run.php in the closure %v = %t, want %t; the fixture proves nothing", report.ClosurePaths, got, tc.dependent)
			}
			maps.DeleteFunc(composed, func(site, _ string) bool { return strings.HasPrefix(site, "unresolved::") })
			if !maps.Equal(composed, below) {
				t.Errorf("chained's calls changed:\n below    %v\n composed %v", below, composed)
			}
		})
	}
}
