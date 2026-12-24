//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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
		{"the pass rebinds it with an untagged edge", []*graph.Edge{call(runB, 4, "")}, nil, false},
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

// builderStoredFiles lists the files a generation holds its own rows for.
func builderStoredFiles(store *store_sqlite.Store, generationID int64) []string {
	var files []string
	for _, node := range store.AtGeneration(generationID).AllNodes() {
		if node.Kind == graph.KindFile {
			files = append(files, strings.TrimPrefix(node.FilePath, builderRepoPrefix+"/"))
		}
	}
	slices.Sort(files)
	return files
}

// builderServedCalls lists every call a reader serves, the open ones included,
// and every link from a test to what it calls.
func builderServedCalls(reader graph.Reader) []string {
	var calls []string
	for _, edge := range reader.AllEdges() {
		if edge.Kind == graph.EdgeCalls || edge.Kind == graph.EdgeTests {
			calls = append(calls, fmt.Sprintf("%s %s %s, line %d", edge.From, edge.Kind, edge.To, edge.Line))
		}
	}
	slices.Sort(calls)
	return calls
}

// TestLayerStoresOnlyTheChangeWhateverItsBaseWasMadeFrom: the base of a
// worktree is the main index or a copy of its rows, and the type passes went
// over those, or it is indexed again from the committed tree without them. Only
// a type pass can bind the calls to Worker.start, because other.ts declares a
// start as well. No change here touches worker.ts or its test, but both import
// size.ts, so every layer reads them again. Whichever base it has, the layer
// must not store them: not for a first commit, not for a second one and not for
// a save. The worktree then lists the same calls and test links as a whole index
// of its files, open calls included.
//
// The type pass puts its edge in the place of the open call. A layer still
// derives the open one, which matched nothing below, so over the typed rows it
// stored both files, with that call in them twice.
//
// A change to what size returns is different: both files use size, so what the
// type pass bound there may be out of date, and the layer stores them.
func TestLayerStoresOnlyTheChangeWhateverItsBaseWasMadeFrom(t *testing.T) {
	tree := func(size string) map[string]string {
		return map[string]string{
			"size.ts":  size,
			"other.ts": "export class Other {\n  start(): number {\n    return 2;\n  }\n}\n",
			"worker.ts": `import { size } from './size';

export class Worker {
  start(): number {
    return 1;
  }
}

export function total(): number {
  return size();
}

export function boot(): number {
  return new Worker().start();
}
`,
			"worker.test.ts": `import { size } from './size';
import { Worker } from './worker';

export function checkWorker(): number {
  return size() + new Worker().start();
}
`,
		}
	}
	const first = "export function size(): number {\n  return 1;\n}\n"
	const second = first + "\nexport function width(): number {\n  return 2;\n}\n"
	const third = second + "\nexport function height(): number {\n  return 3;\n}\n"
	const saved = third + "\nexport function depth(): number {\n  return 4;\n}\n"
	const reshaped = "export function size(): string {\n  return 'one';\n}\n"

	for _, typed := range []bool{true, false} {
		t.Run(map[bool]string{true: "the rows of the main index", false: "indexed again"}[typed], func(t *testing.T) {
			builderIsolateGit(t)
			index := builderIndex
			if typed {
				t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
				types := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
				types.RegisterProvider(tstypes.NewProvider(tstypes.TypeScriptSpec(), zap.NewNop()))
				t.Cleanup(func() { _ = types.Close() })
				index = semanticIndexOver(types, builderRegistry)
			}
			repo := builderTempDir(t, "typed")
			builderGit(t, repo, "init", "--initial-branch=main")
			commit := func(files map[string]string) string {
				builderWriteTree(t, repo, files)
				builderGit(t, repo, "add", "-A")
				builderGit(t, repo, "commit", "-m", "tree")
				return builderGit(t, repo, "rev-parse", "HEAD^{tree}")
			}
			baseTree := commit(tree(first))
			store := builderOpenStore(t, "base")
			index(t, store, repo)
			start := builderRepoPrefix + "/worker.ts::Worker.start"
			if _, bound := builderCallTargets(store, builderRepoPrefix+"/worker.ts::boot")[start]; bound != typed {
				t.Fatalf("a call to start is bound in the base = %t, want %t; the fixture proves nothing", bound, typed)
			}
			tested := slices.ContainsFunc(store.GetInEdges(start), func(edge *graph.Edge) bool { return edge.Kind == graph.EdgeTests })
			if tested != typed {
				t.Fatalf("a test links to start in the base = %t, want %t; the fixture proves nothing", tested, typed)
			}

			commitLayer := func(targetTree string) (int64, BuildReport) {
				t.Helper()
				id, report, err := builderNewBuilder(store).BuildCommitLayer(t.Context(), CommitLayerRequest{
					Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "layer-" + targetTree, CheckoutID: "checkout-fixture"},
					Base:     store, RepoDir: repo, RootPath: repo, BaseTreeOID: baseTree, TargetTreeOID: targetTree,
					RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
				})
				if err != nil {
					t.Fatalf("BuildCommitLayer: %v", err)
				}
				return id, report
			}
			checkStored := func(step string, id int64, report BuildReport, stored ...string) {
				t.Helper()
				for _, file := range []string{"worker.ts", "worker.test.ts"} {
					if !slices.Contains(report.ClosureDependentPaths, file) {
						t.Fatalf("%s: %s was not read again (dependents %v); the fixture proves nothing", step, file, report.ClosureDependentPaths)
					}
				}
				if got := builderStoredFiles(store, id); !slices.Equal(got, stored) {
					t.Errorf("%s: the layer stores %v, want %v", step, got, stored)
				}
			}
			check := func(step string, id int64, report BuildReport, view graph.Reader, stored ...string) {
				t.Helper()
				checkStored(step, id, report, stored...)
				whole := builderOpenStore(t, "whole")
				index(t, whole, repo)
				if got, want := builderServedCalls(view), builderServedCalls(whole); !slices.Equal(got, want) {
					t.Errorf("%s: the worktree lists the calls\n%s\na whole index lists\n%s", step, strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			}

			id, report := commitLayer(commit(tree(second)))
			check("first commit", id, report, builderComposed(t, store, id), "size.ts")

			files := tree(third)
			files["other.ts"] += "\nexport function another(): number {\n  return 5;\n}\n"
			id, report = commitLayer(commit(files))
			view := builderComposed(t, store, id)
			check("second commit", id, report, view, "other.ts", "size.ts")

			builderWriteFile(t, repo, "size.ts", saved)
			dirty, report, err := builderNewBuilder(store).BuildDirtyLayer(t.Context(), DirtyLayerRequest{
				Identity: builderDirtyIdentity(), Base: commitLayerBase{Reader: view}, CheckoutRoot: repo,
				RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			})
			if err != nil {
				t.Fatalf("BuildDirtyLayer: %v", err)
			}
			check("save", dirty, report, propComposeStack(t, store, id, dirty), "size.ts")

			id, report = commitLayer(commit(tree(reshaped)))
			if typed {
				checkStored("reshaped", id, report, "size.ts", "worker.test.ts", "worker.ts")
			} else {
				checkStored("reshaped", id, report, "size.ts")
			}
		})
	}
}

// TestOpenCallBoundBelowServesItsFileFromBelow pins when a provider's edge in
// the layer below stands for a call the pass left open, so that the file is
// served from below: for the same call, one edge for one call, and only while
// nothing the file uses was reshaped or removed.
func TestOpenCallBoundBelowServesItsFileFromBelow(t *testing.T) {
	path := builderRepoPrefix + "/caller.ts"
	use := &graph.Node{ID: path + "::use", Kind: graph.KindFunction, Name: "use", FilePath: path, Language: "typescript"}
	run, stop, open := builderRepoPrefix+"/a.ts::Runner.run", builderRepoPrefix+"/b.ts::stop", "unresolved::*.run"
	call := func(to string, line int) *graph.Edge {
		return &graph.Edge{From: use.ID, To: to, Kind: graph.EdgeCalls, FilePath: path, Line: line}
	}
	bound := func(to string) *graph.Edge {
		return semantic.NewSemanticEdge(use.ID, to, graph.EdgeCalls, path, 4, "typescript-types")
	}
	tests := func(to string, line int) *graph.Edge {
		return &graph.Edge{From: use.ID, To: to, Kind: graph.EdgeTests, FilePath: path, Line: line, Origin: graph.OriginASTInferred}
	}
	inferred := call(run, 4)
	inferred.Meta = map[string]any{"semantic_source": "typescript-types", "resolution_strategy": "inferred"}
	set := func(ids ...string) map[string]struct{} {
		out := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			out[id] = struct{}{}
		}
		return out
	}
	for _, tc := range []struct {
		name                                    string
		carried, below                          []*graph.Edge
		changed, survivors, reshaped, rederived map[string]struct{}
		fromBelow                               bool
	}{
		{name: "the same call", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(run)}, fromBelow: true},
		{name: "a name with its repository", carried: []*graph.Edge{call(builderRepoPrefix+"::unresolved::stop", 4)}, below: []*graph.Edge{bound(stop)}, fromBelow: true},
		{name: "the target is in a changed file", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(run)},
			changed: set(builderRepoPrefix + "/a.ts"), survivors: set(run), fromBelow: true},
		{name: "the target is gone", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(run)},
			changed: set(builderRepoPrefix + "/a.ts")},
		{name: "the file uses a reshaped declaration", carried: []*graph.Edge{call(open, 4), call(stop, 3)}, below: []*graph.Edge{bound(run), call(stop, 3)},
			changed: set(builderRepoPrefix + "/b.ts"), survivors: set(stop), reshaped: set(stop)},
		{name: "a declaration of another file was reshaped", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(run)}, reshaped: set(stop), fromBelow: true},
		{name: "another line", carried: []*graph.Edge{call(open, 5)}, below: []*graph.Edge{bound(run)}},
		{name: "another name", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(stop)}},
		{name: "two open calls, one bound", carried: []*graph.Edge{call(open, 4), call("unresolved::run", 4)}, below: []*graph.Edge{bound(run)}},
		{name: "bound without a provider", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{call(run, 4)}},
		{name: "a test link made from the call", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(run), tests(run, 4)}, fromBelow: true},
		{name: "a test link moved up to the call", carried: []*graph.Edge{call(open, 4), call(run, 9), tests(run, 9)}, below: []*graph.Edge{bound(run), call(run, 9), tests(run, 4)}, fromBelow: true},
		{name: "a test link made from another call", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(run), tests(run, 9)}},
		{name: "a test link the pass no longer makes", carried: []*graph.Edge{call(run, 4)}, below: []*graph.Edge{bound(run), tests(run, 4)}},
		{name: "bound by both, inferred by the provider", carried: []*graph.Edge{call(run, 4)}, below: []*graph.Edge{inferred}, fromBelow: true},
		{name: "the language was checked again", carried: []*graph.Edge{call(open, 4)}, below: []*graph.Edge{bound(run)}, rederived: set("typescript")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := newBuilderPathPayload([]*graph.Node{use}, tc.carried, set(path))
			payload.survivors, payload.reshaped, payload.rederived = tc.survivors, tc.reshaped, tc.rederived
			got := payload.matchesBase(path, []*graph.Node{use}, map[string][]*graph.Edge{use.ID: tc.below}, nil, tc.changed)
			if got != tc.fromBelow {
				t.Errorf("served from below = %t, want %t", got, tc.fromBelow)
			}
		})
	}
}
