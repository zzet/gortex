//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
)

// The closure's reference-driven cases.
//
// Each one is a minimised reproducer of a way the closure can come up short of
// "what else must this generation carry": a reference the change INTRODUCES has
// no base edge to walk, an added file has no base nodes at all, a definition
// the change introduces has untouched files already parked on its placeholder,
// a module-local import names a package no base edge points at, a closure
// file's own references sit one hop further out than the seeds', and a clone
// pair is recorded in two files at once.
//
// They are stated the same way — build the layer, then require the composition
// to answer like a plain whole index of the tree it describes — with the
// closure's own path list asserted alongside, so a case that starts passing for
// an unrelated reason is still caught naming the file it was about.
//
// The two producer cases are the exception. They cover what the generation says
// about itself where no closure walk can close the gap: a corpus statistic
// computed over a file set, and a closure the cap cut short.

// TestClosureCarriesIntroducedCallTarget pins the reference a change
// INTRODUCES. core.go gains a call to Helper, which it did not make before, so
// no base edge out of core.go names helper.go: a closure that walks only base
// edges re-derives core.go against a world its new call cannot bind in.
func TestClosureCarriesIntroducedCallTarget(t *testing.T) {
	treeA := map[string]string{
		"types.go": closureFixtureTypes,
		"core.go": `package fixture

func Compute(o Options) Result {
	return Result{}
}
`,
		"helper.go": `package fixture

func Helper() Result {
	return Result{}
}
`,
		"island.go": `package fixture

func Island() Result {
	return Result{}
}
`,
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["core.go"] = `package fixture

func Compute(o Options) Result {
	return Helper()
}
`

	c := buildClosureCase(t, treeA, treeB)
	assertClosureCarries(t, c.report, "helper.go")
	builderAssertReadersAgree(t, c.composed, c.flat)
}

// TestClosureResolvesAddedFileAgainstBase pins the added file. added.go has no
// base nodes at all, so a closure seeded from the base layer's edges is empty
// for it and the pass re-derives it against an empty world — its own parameter
// type and its call both park on stubs a whole index of the same tree binds.
func TestClosureResolvesAddedFileAgainstBase(t *testing.T) {
	treeA := map[string]string{
		"types.go": closureFixtureTypes,
		"helper.go": `package fixture

func Helper() Result {
	return Result{}
}
`,
		"island.go": `package fixture

func Island() Result {
	return Result{}
}
`,
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["added.go"] = `package fixture

func Added(o Options) Result {
	return Helper()
}
`

	c := buildClosureCase(t, treeA, treeB)
	assertClosureCarries(t, c.report, "helper.go", "types.go")
	builderAssertReadersAgree(t, c.composed, c.flat)
}

// TestClosureCarriesPlaceholderReferrers pins the reverse direction of an
// INTRODUCED definition. caller.go calls Helper in the base tree, where nothing
// defines it, so the base parks the call on an `unresolved::Helper`
// placeholder. The change adds helper.go — a file with no base nodes, so no
// base edge and no reference fact links it to caller.go, and a reverse frontier
// walked from the seeds' base nodes finds nothing. A whole index of the target
// tree binds the call; a generation that never re-derives caller.go leaves the
// stale placeholder edge showing through from below.
func TestClosureCarriesPlaceholderReferrers(t *testing.T) {
	treeA := map[string]string{
		"types.go": closureFixtureTypes,
		"caller.go": `package fixture

func Call(o Options) Result {
	return Helper()
}
`,
		"island.go": `package fixture

func Island() Result {
	return Result{}
}
`,
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["helper.go"] = `package fixture

func Helper() Result {
	return Result{}
}
`

	c := buildClosureCase(t, treeA, treeB)
	assertClosureCarries(t, c.report, "caller.go")
	builderAssertReadersAgree(t, c.composed, c.flat)
}

// TestClosureResolvesModuleLocalImport pins the module-local import. core.go
// gains an import of a package inside its own module; without the package's
// files and the module manifest in the generation, the pass cannot confirm the
// package exists, classifies the path as stdlib, and mints PERMANENT PATHLESS
// stubs for it — identities no file mask can reach.
//
// The assertion is therefore stated twice: the composition must agree with a
// whole index, AND the generation must carry no pathless identity at all. A
// tombstoned stub would satisfy the first on its own reads while still being
// the wrong payload.
func TestClosureResolvesModuleLocalImport(t *testing.T) {
	treeA := map[string]string{
		"go.mod":   "module fixture\n\ngo 1.22\n",
		"types.go": closureFixtureTypes,
		"sub/sub.go": `package sub

type Payload struct{}

func Assist() Payload {
	return Payload{}
}
`,
		"core.go": `package fixture

func Compute(o Options) Result {
	return Result{}
}
`,
		"island.go": `package fixture

func Island() Result {
	return Result{}
}
`,
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["core.go"] = `package fixture

import "fixture/sub"

func Compute(o Options) Result {
	sub.Assist()
	return Result{}
}
`

	c := buildClosureCase(t, treeA, treeB)
	assertClosureCarries(t, c.report, "sub/sub.go", "go.mod")
	if c.report.UnmaskedPayloadNodes != 0 {
		t.Errorf("the generation carries %d pathless identities, want none; tombstones=%d",
			c.report.UnmaskedPayloadNodes, c.report.NodeTombstones)
	}
	for _, node := range c.store.AtGeneration(c.report.GenerationID).AllNodes() {
		if node != nil && node.FilePath == "" {
			t.Errorf("the generation carries a pathless identity %q (kind %s)", node.ID, node.Kind)
		}
	}
	builderAssertReadersAgree(t, c.composed, c.flat)
}

// TestClosureReadsOneHopAndWithholdsDeclaredContext pins the hop bound. Only
// core.go changes; mid.go is one hop out and deep.go is two. mid.go is read so
// core.go binds its call, and it is DECLARED context: its bytes did not change
// and no declaration it reads changed shape, so the layer below keeps serving
// its payload and nothing it resolves into (deep.go) is read at all. A walk to
// a fixed point here is what dragged a whole repository behind one edit.
func TestClosureReadsOneHopAndWithholdsDeclaredContext(t *testing.T) {
	treeA := map[string]string{
		"types.go": closureFixtureTypes,
		"core.go": `package fixture

func Compute(o Options) Result {
	return Mid()
}
`,
		"mid.go": `package fixture

func Mid() Result {
	return Deep()
}
`,
		"deep.go": `package fixture

func Deep() Result {
	return Result{}
}
`,
		"island.go": `package fixture

func Island() Result {
	return Result{}
}
`,
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["core.go"] = `package fixture

func Compute(o Options, again Options) Result {
	return Mid()
}
`

	c := buildClosureCase(t, treeA, treeB)
	assertClosureCarries(t, c.report, "mid.go")
	if slices.Contains(c.report.ClosurePaths, "deep.go") {
		t.Errorf("the closure reads deep.go, two hops out: %v", c.report.ClosurePaths)
	}
	if !slices.Contains(c.report.ClosureDeclaredPaths, "mid.go") {
		t.Errorf("mid.go is not declared context: declared %v, dependents %v",
			c.report.ClosureDeclaredPaths, c.report.ClosureDependentPaths)
	}
	if len(c.report.ContextRetainedPaths) != 0 {
		t.Errorf("the generation retained context payload for %v", c.report.ContextRetainedPaths)
	}
	builderAssertReadersAgree(t, c.composed, c.flat)
}

// closureCloneBody is a function body long enough to carry a clone signature —
// near-duplicate detection ignores anything under a couple of dozen normalised
// tokens — written so two copies of it normalise to the same token stream.
const closureCloneBody = `	a := o
	b := a
	c := b
	d := c
	e := d
	f := e
	_ = f
	return Result{}
`

// TestClosureCarriesCloneCounterpart pins the similarity relation. mid.go is
// pulled into the closure because core.go calls it, and twin.go is its
// near-duplicate — a relation the base layer records as a symmetric PAIR of
// edges, one in each file. Claiming mid.go without twin.go replaces mid.go's
// half of the pair with nothing while twin.go's half keeps showing through
// from below, which is a composed graph where a symmetric relation points only
// one way.
func TestClosureCarriesCloneCounterpart(t *testing.T) {
	treeA := map[string]string{
		"types.go": closureFixtureTypes,
		"core.go": `package fixture

func Compute(o Options) Result {
	return Mid(o)
}
`,
		"mid.go":  "package fixture\n\nfunc Mid(o Options) Result {\n" + closureCloneBody + "}\n",
		"twin.go": "package fixture\n\nfunc Twin(o Options) Result {\n" + closureCloneBody + "}\n",
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["core.go"] = `package fixture

func Compute(o Options, again Options) Result {
	return Mid(o)
}
`

	c := buildClosureCase(t, treeA, treeB)
	// The pair has to exist in the base at all, or the case is testing nothing.
	if len(c.flat.GetOutEdges(builderRepoPrefix+"/mid.go::Mid")) == 0 {
		t.Fatal("the fixture's two bodies are not clones; the case cannot show anything")
	}
	// mid.go is read so core.go binds its call, and withheld whole: the
	// generation never claims it, so its half of the pair keeps showing through
	// from below beside twin.go's, and twin.go need not be read.
	assertClosureCarries(t, c.report, "mid.go")
	if slices.Contains(c.report.ClosurePaths, "twin.go") {
		t.Errorf("the closure reads twin.go, the counterpart of a file it only reads: %v", c.report.ClosurePaths)
	}
	builderAssertReadersAgree(t, c.composed, c.flat)
	// It cannot reach a pair the change CREATES between a claimed file and an
	// untouched one, and it cannot re-derive a corpus statistic from part of a
	// corpus, so the build says so rather than letting the reader assume the
	// relation is whole.
	assertProducerState(t, c.report, string(graphview.CapSimilarity),
		store_sqlite.ProducerStateIncomplete, "corpus")
}

// TestClosureCarriesTheChangedBodysCloneCounterpart pins the other side of the
// similarity relation: the CHANGED file is one half of a near-duplicate pair
// and its body edit breaks the pair. twin.go records the other half in its own
// file, so it is a dependent of the change — re-derived and claimed — not
// context the change merely reads.
func TestClosureCarriesTheChangedBodysCloneCounterpart(t *testing.T) {
	treeA := map[string]string{
		"types.go": closureFixtureTypes,
		"core.go":  "package fixture\n\nfunc Compute(o Options) Result {\n" + closureCloneBody + "}\n",
		"twin.go":  "package fixture\n\nfunc Twin(o Options) Result {\n" + closureCloneBody + "}\n",
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["core.go"] = "package fixture\n\nfunc Compute(o Options) Result {\n\treturn Result{}\n}\n"

	c := buildClosureCase(t, treeA, treeB)
	if len(c.store.AtGeneration(0).GetOutEdges(builderRepoPrefix+"/core.go::Compute")) == 0 {
		t.Fatal("the fixture's two bodies are not clones in the base; the case cannot show anything")
	}
	if !slices.Contains(c.report.ClosureDependentPaths, "twin.go") {
		t.Errorf("twin.go is not a dependent of the body edit: declared %v, dependents %v",
			c.report.ClosureDeclaredPaths, c.report.ClosureDependentPaths)
	}
	builderAssertReadersAgree(t, c.composed, c.flat)
}

// TestSimilarityProducerFollowsTheClonePass pins the other state: with
// near-duplicate detection switched off, the generation writes no similarity at
// all, which is a different fact from writing a partial one and is reported as
// one.
func TestSimilarityProducerFollowsTheClonePass(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	tree := map[string]string{
		"types.go": closureFixtureTypes,
		"core.go": `package fixture

func Compute(o Options) Result {
	return Result{}
}
`,
	}
	builderWriteTree(t, dir, tree)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "A")
	baseTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)

	tree["core.go"] = `package fixture

func Compute(o Options, again Options) Result {
	return Result{}
}
`
	builderWriteTree(t, dir, tree)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "B")
	targetTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")

	builder := builderNewBuilder(store)
	off := false
	builder.Config.Coverage.Clones.Enabled = &off
	_, report, err := builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind:  "dedicated_graph",
			GraphID:    "graph-closure",
			LayerID:    "layer-" + targetTree,
			CheckoutID: "checkout-closure",
		},
		Base:          store,
		RepoDir:       dir,
		BaseTreeOID:   baseTree,
		TargetTreeOID: targetTree,
		RootPath:      dir,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	assertProducerState(t, report, string(graphview.CapSimilarity),
		store_sqlite.ProducerStateDisabledByConfig, "switched off")
}

type closurePlanningSource map[string]source.FileMeta

func (s closurePlanningSource) Open(path string) (io.ReadCloser, source.FileMeta, error) {
	meta, ok := s[path]
	if !ok {
		return nil, source.FileMeta{}, source.ErrNotInSource
	}
	return io.NopCloser(strings.NewReader("package fixture\n")), meta, nil
}

func (s closurePlanningSource) Stat(path string) (source.FileMeta, error) {
	meta, ok := s[path]
	if !ok {
		return source.FileMeta{}, source.ErrNotInSource
	}
	return meta, nil
}

func (s closurePlanningSource) Walk(ctx context.Context, yield func(source.FileMeta) error) error {
	for _, meta := range s {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := yield(meta); err != nil {
			return err
		}
	}
	return nil
}

func (closurePlanningSource) Identity() string { return "closure-planning" }
func (closurePlanningSource) Close() error     { return nil }

func benchmarkClosurePlanningFixture(fileCount int) (*SparseGenerationBuilder, *closurePlanningBase, BuildRequest) {
	const repo = "bench"
	baseGraph := graph.New()
	seedPath := repo + "/seed.go"
	seedID := seedPath + "::Seed"
	baseGraph.AddNode(&graph.Node{
		ID: seedID, Name: "Seed", Kind: graph.KindFunction,
		FilePath: seedPath, RepoPrefix: repo,
	})
	target := make(closurePlanningSource, fileCount)
	for i := 0; i < fileCount; i++ {
		rel := "dep_" + strconv.Itoa(i) + ".go"
		graphPath := repo + "/" + rel
		id := graphPath + "::Dependency"
		baseGraph.AddNode(&graph.Node{
			ID: id, Name: "Dependency", Kind: graph.KindFunction,
			FilePath: graphPath, RepoPrefix: repo,
		})
		baseGraph.AddEdge(&graph.Edge{
			From: seedID, To: id, Kind: graph.EdgeCalls, FilePath: seedPath,
		})
		target[rel] = source.FileMeta{Path: rel, Size: 16}
	}
	base := &closurePlanningBase{LayerBase: baseGraph}
	builder := &SparseGenerationBuilder{Logger: zap.NewNop()}
	builder.Config.AffectedByReresolveMax = fileCount + 1
	return builder, base, BuildRequest{
		Base: base, Target: target, RepoPrefix: repo,
	}
}

func TestAffectedClosureStopsAfterCanceledBaseRead(t *testing.T) {
	builder, base, req := benchmarkClosurePlanningFixture(100)
	deleted := map[string]struct{}{"seed.go": {}}
	ctx, cancel := context.WithCancel(context.Background())
	base.afterFileNodes = cancel

	var report BuildReport
	closure, err := builder.affectedClosureContext(ctx, req, nil, deleted, &report)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("affectedClosureContext error = %v, want context.Canceled", err)
	}
	if closure != nil {
		t.Fatalf("closure = %v, want nil", closure)
	}
	if base.fileNodeCalls != 1 {
		t.Fatalf("file-node calls = %d, want 1", base.fileNodeCalls)
	}
	if base.inEdgeCalls != 0 || base.outEdgeCalls != 0 || base.nodeCalls != 0 {
		t.Fatalf("graph calls after cancellation: in=%d out=%d nodes=%d",
			base.inEdgeCalls, base.outEdgeCalls, base.nodeCalls)
	}
}

func TestSemanticShapeAdjacencyStopsAfterEachCanceledBatch(t *testing.T) {
	tests := []struct {
		name string
		hook func(*closurePlanningBase, context.CancelFunc)
		want [4]int
	}{
		{
			name: "in edges",
			hook: func(base *closurePlanningBase, cancel context.CancelFunc) {
				base.afterInEdges = cancel
			},
			want: [4]int{1, 1, 0, 0},
		},
		{
			name: "out edges",
			hook: func(base *closurePlanningBase, cancel context.CancelFunc) {
				base.afterOutEdges = cancel
			},
			want: [4]int{1, 1, 1, 0},
		},
		{
			name: "missing nodes",
			hook: func(base *closurePlanningBase, cancel context.CancelFunc) {
				base.afterNodes = cancel
			},
			want: [4]int{1, 1, 1, 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, base, req := benchmarkSemanticReverseFanoutFixture(1)
			baseGraph := base.LayerBase.(*graph.Graph)
			seedNodes := baseGraph.FindNodesByName("Seed")
			if len(seedNodes) != 1 {
				t.Fatalf("Seed nodes = %d, want 1", len(seedNodes))
			}
			const pathlessParamID = "builtin::int"
			baseGraph.AddNode(&graph.Node{
				ID: pathlessParamID, Name: "int", Kind: graph.KindParam,
				Meta: map[string]any{"position": 0, "type": "int"},
			})
			baseGraph.AddEdge(&graph.Edge{
				From: pathlessParamID, To: seedNodes[0].ID, Kind: graph.EdgeParamOf,
			})

			ctx, cancel := context.WithCancel(context.Background())
			tt.hook(base, cancel)
			_, err := builderSemanticSeedNodeIDs(
				ctx,
				req,
				[]string{builderGraphPath(req.RepoPrefix, "seed.go")},
				nil,
				newBuilderSemanticTarget(map[string]struct{}{"seed.go": {}}),
			)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("builderSemanticSeedNodeIDs error = %v, want context.Canceled", err)
			}
			got := [4]int{base.fileNodeCalls, base.inEdgeCalls, base.outEdgeCalls, base.nodeCalls}
			if got != tt.want {
				t.Fatalf("base reads = %v, want %v; a read continued after cancellation", got, tt.want)
			}
		})
	}
}

func BenchmarkSparsePlanningCanceledClosure(b *testing.B) {
	const fileCount = 1000
	builder, base, req := benchmarkClosurePlanningFixture(fileCount)
	deleted := map[string]struct{}{"seed.go": {}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var report BuildReport
		closure, err := builder.affectedClosureContext(ctx, req, nil, deleted, &report)
		if !errors.Is(err, context.Canceled) {
			b.Fatalf("affectedClosureContext error = %v, want context.Canceled", err)
		}
		if closure != nil {
			b.Fatalf("closure = %v, want nil", closure)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(base.calls())/float64(b.N), "base_calls/op")
}

func BenchmarkSparsePlanningUnchangedReverseFanout(b *testing.B) {
	const fileCount = 900
	builder, base, req := benchmarkSemanticReverseFanoutFixture(fileCount)
	present := map[string]struct{}{"seed.go": {}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var report BuildReport
		closure, err := builder.affectedClosureContext(context.Background(), req, present, nil, &report)
		if err != nil {
			b.Fatal(err)
		}
		if len(closure) != 0 {
			b.Fatalf("closure files = %d, want 0", len(closure))
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(base.calls())/float64(b.N), "base_calls/op")
}

func TestSemanticReverseFanoutSkipsBodyOnlyChange(t *testing.T) {
	builder, _, req := benchmarkSemanticReverseFanoutFixture(20)
	var report BuildReport
	closure, err := builder.affectedClosureContext(
		context.Background(), req, map[string]struct{}{"seed.go": {}}, nil, &report)
	if err != nil {
		t.Fatal(err)
	}
	if len(closure) != 0 {
		t.Fatalf("body-only closure = %v, want no reverse dependents", closure)
	}
}

func TestSemanticReverseFanoutKeepsShapeChange(t *testing.T) {
	const dependentCount = 20
	builder, _, req := benchmarkSemanticReverseFanoutFixture(dependentCount)
	target := req.Target.(semanticPlanningSource)
	const changed = "package fixture\n\nfunc Seed(value int) {}\n"
	target.bodies["seed.go"] = changed
	target.files["seed.go"] = source.FileMeta{Path: "seed.go", Size: int64(len(changed))}
	req.Target = target

	var report BuildReport
	closure, err := builder.affectedClosureContext(
		context.Background(), req, map[string]struct{}{"seed.go": {}}, nil, &report)
	if err != nil {
		t.Fatal(err)
	}
	if len(closure) != dependentCount {
		t.Fatalf("shape-change closure files = %d, want %d: %v", len(closure), dependentCount, closure)
	}
}

func TestSemanticReverseFanoutFallsBackForDeletedFile(t *testing.T) {
	const dependentCount = 20
	builder, _, req := benchmarkSemanticReverseFanoutFixture(dependentCount)

	var report BuildReport
	closure, err := builder.affectedClosureContext(
		context.Background(), req, nil, map[string]struct{}{"seed.go": {}}, &report)
	if err != nil {
		t.Fatal(err)
	}
	if len(closure) != dependentCount {
		t.Fatalf("deleted-file fallback closure files = %d, want %d: %v", len(closure), dependentCount, closure)
	}
}

func TestSemanticReverseFanoutFallsBackForIncompleteTargetExtraction(t *testing.T) {
	const dependentCount = 20
	builder, _, req := benchmarkSemanticReverseFanoutFixture(dependentCount)
	builder.Registry = parser.NewRegistry()

	var report BuildReport
	closure, err := builder.affectedClosureContext(
		context.Background(), req, map[string]struct{}{"seed.go": {}}, nil, &report)
	if err != nil {
		t.Fatal(err)
	}
	if len(closure) != dependentCount {
		t.Fatalf("incomplete-target fallback closure files = %d, want %d: %v", len(closure), dependentCount, closure)
	}
}

func TestSemanticReverseFanoutNamedPathlessBuiltinMatchesLegacy(t *testing.T) {
	treeA := map[string]string{
		"seed.go":   "package fixture\n\nfunc Seed(value int) int { return value }\n",
		"caller.go": "package fixture\n\nfunc Caller() int { return Seed(1) }\n",
	}
	treeB := make(map[string]string, len(treeA))
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["seed.go"] = "package fixture\n\nfunc Seed(value int) int {\n\tnext := value\n\treturn next\n}\n"

	optimized := buildClosureCase(t, treeA, treeB)
	legacy := buildClosureCaseWithEvidenceFailure(t, treeA, treeB, "seed.go")
	if slices.Contains(optimized.report.ClosurePaths, "caller.go") {
		t.Fatalf("optimized body-only closure unexpectedly carries caller.go: %v", optimized.report.ClosurePaths)
	}
	assertClosureCarries(t, legacy.report, "caller.go")

	pathlessInt := false
	for _, node := range optimized.store.FindNodesByName("int") {
		if node != nil && node.Name == "int" && node.FilePath == "" {
			pathlessInt = true
			break
		}
	}
	if !pathlessInt {
		t.Fatal("fixture has no named pathless int node; it does not cover resolution-insensitive shape parity")
	}
	// Compare the two generation strategies directly. The generic flat helper
	// intentionally leaves workspace/project identity off pathless builtins,
	// while sparse generations stamp the request identity; that fixture-only
	// metadata difference is unrelated to reverse-fanout parity.
	builderAssertReadersAgree(t, optimized.composed, legacy.composed)
}

func TestSemanticReverseFanoutBodyOnlyParity(t *testing.T) {
	treeA := map[string]string{
		"seed.go":   "package fixture\n\nfunc Seed() {}\n",
		"caller.go": "package fixture\n\nfunc Caller() { Seed() }\n",
		"other.go":  "package fixture\n\nfunc Other() { Seed() }\n",
	}
	treeB := make(map[string]string, len(treeA))
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["seed.go"] = "package fixture\n\nfunc Seed() {\n\t// body-only edit\n}\n"

	c := buildClosureCase(t, treeA, treeB)
	for _, path := range []string{"caller.go", "other.go"} {
		if slices.Contains(c.report.ClosurePaths, path) {
			t.Errorf("body-only closure unexpectedly carries %q: %v", path, c.report.ClosurePaths)
		}
	}
	builderAssertReadersAgree(t, c.composed, c.flat)
}

func TestClosureTruncationNarrowsProducers(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	treeA := map[string]string{
		"types.go": closureFixtureTypes,
		"core.go": `package fixture

func Compute(o Options) Result {
	return Mid()
}
`,
		"mid.go": `package fixture

func Mid() Result {
	return Deep()
}
`,
		"deep.go": `package fixture

func Deep() Result {
	return Result{}
}
`,
	}
	builderWriteTree(t, dir, treeA)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "A")
	baseTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)

	treeA["core.go"] = `package fixture

func Compute(o Options, again Options) Result {
	return Mid()
}
`
	builderWriteTree(t, dir, treeA)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "B")
	targetTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")

	builder := builderNewBuilder(store)
	builder.Config.AffectedByReresolveMax = 1
	_, report, err := builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind:  "dedicated_graph",
			GraphID:    "graph-closure",
			LayerID:    "layer-" + targetTree,
			CheckoutID: "checkout-closure",
		},
		Base:          store,
		RepoDir:       dir,
		BaseTreeOID:   baseTree,
		TargetTreeOID: targetTree,
		RootPath:      dir,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	if !report.ClosureTruncated || !report.ClosureDeclaredTruncated || report.ClosureDependentsTruncated {
		t.Fatalf("the closure was not declared-truncated at a cap of 1: truncated=%v dep=%v decl=%v closure=%v",
			report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated, report.ClosurePaths)
	}
	if report.ClosureCap != 1 {
		t.Errorf("ClosureCap = %d, want 1", report.ClosureCap)
	}
	if report.ClosureDeclaredCap != 1 || report.ClosureDeclaredCapSource != declaredCapSourceOperatorInherited {
		t.Errorf("ClosureDeclaredCap = (%d, %q), want (1, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceOperatorInherited)
	}
	if len(report.ClosurePaths) != 1 {
		t.Errorf("the closure carries %v, want one path", report.ClosurePaths)
	}
	for _, producer := range []string{
		string(graphview.CapResolutionLocal),
		string(graphview.CapIncomingEdges),
	} {
		// The reason has to name the cap and class the walk hit, or a reader
		// is told the generation is thin without being told how thin.
		assertProducerState(t, report, producer, store_sqlite.ProducerStateIncomplete, "1")
		assertProducerState(t, report, producer, store_sqlite.ProducerStateIncomplete, "declared context")
		assertProducerState(t, report, producer, store_sqlite.ProducerStateIncomplete, "index.affected_by_reresolve_max")
	}
}
