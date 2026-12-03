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
	err := carrySemanticIntoRetained(corpus, payload, []string{path},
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
