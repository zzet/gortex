//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// setupRepoWithTestAndIface creates a repo with an interface, a type
// satisfying it, a production function, and a test function calling that
// production function. Used to assert EdgeImplements + EdgeTests get
// emitted by the global graph passes.
func setupRepoWithTestAndIface(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/"+name+"\n\ngo 1.22\n")
	writeFile(t, filepath.Join(dir, "main.go"), `package main

type Greeter interface {
	Greet() string
}

type EnglishGreeter struct{}

func (e EnglishGreeter) Greet() string { return "hello" }

func RunGreet(g Greeter) string { return g.Greet() }
`)
	writeFile(t, filepath.Join(dir, "main_test.go"), `package main

import "testing"

func TestRunGreet(t *testing.T) {
	got := RunGreet(EnglishGreeter{})
	if got != "hello" {
		t.Fatalf("want hello, got %q", got)
	}
}
`)
	return dir
}

// TestMultiIndexer_IndexAll_GlobalPassesProduceEdges verifies the multi-
// repo orchestrator runs the graph-wide derivation passes (test edges,
// implements) once after the per-repo deferred loop, leaving the same
// edges in place that the old per-repo loop produced.
func TestMultiIndexer_IndexAll_GlobalPassesProduceEdges(t *testing.T) {
	repoA := setupRepoWithTestAndIface(t, "repo-a")
	repoB := setupRepoWithTestAndIface(t, "repo-b")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a"},
			{Path: repoB, Name: "repo-b"},
		},
	}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())

	results, err := mi.IndexAll()
	require.NoError(t, err)
	require.Len(t, results, 2)

	// EdgeImplements: each repo has EnglishGreeter satisfying Greeter.
	// At least one per repo (InferImplements walks the full shared
	// graph; cross-repo matches via interface name only would multiply,
	// but the names are the same in both repos so only same-repo
	// satisfiers count via the identical method-set check).
	assert.Greater(t, countEdges(g, graph.EdgeImplements), 0,
		"expected EdgeImplements after IndexAll")

	// EdgeTests: TestRunGreet calls RunGreet — one per repo.
	assert.GreaterOrEqual(t, countEdges(g, graph.EdgeTests), 2,
		"expected at least one EdgeTests per repo after IndexAll")

	// Test-marker stamped on the test function nodes.
	testFuncs := 0
	for _, n := range g.AllNodes() {
		if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
			continue
		}
		if isTest, _ := n.Meta["is_test"].(bool); isTest {
			testFuncs++
		}
	}
	assert.GreaterOrEqual(t, testFuncs, 2, "is_test should be stamped on TestRunGreet in each repo")
}

// TestMultiIndexer_GlobalGraphPassPipeline_Idempotent verifies that running
// the live global-pass pipeline a second time does not mutate edge counts
// (graph dedup + resolver passes skip already-present edges).
func TestMultiIndexer_GlobalGraphPassPipeline_Idempotent(t *testing.T) {
	repoA := setupRepoWithTestAndIface(t, "repo-a")
	repoB := setupRepoWithTestAndIface(t, "repo-b")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a"},
			{Path: repoB, Name: "repo-b"},
		},
	}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = mi.IndexAll()
	require.NoError(t, err)

	implsBefore := countEdges(g, graph.EdgeImplements)
	testsBefore := countEdges(g, graph.EdgeTests)
	overridesBefore := countEdges(g, graph.EdgeOverrides)
	require.Greater(t, implsBefore, 0)
	require.Greater(t, testsBefore, 0)

	// Re-run the global passes. None of the three should add duplicates.
	mi.runGlobalGraphPasses(context.Background(), mi.graph, nil, false)
	mi.runGlobalGraphPasses(context.Background(), mi.graph, nil, false)

	assert.Equal(t, implsBefore, countEdges(g, graph.EdgeImplements),
		"InferImplements re-emission should be idempotent")
	assert.Equal(t, overridesBefore, countEdges(g, graph.EdgeOverrides),
		"InferOverrides re-emission should be idempotent")
	assert.Equal(t, testsBefore, countEdges(g, graph.EdgeTests),
		"markTestSymbolsAndEmitEdges re-emission should be idempotent")
}

// TestMultiIndexer_BeginEndBatch_DefersGlobalPasses asserts that batch
// mode actually skips per-repo execution of the global passes and that
// EndBatch fills them in. Uses TrackRepoCtx (the warmup path), which is
// the loop where the O(R²) regression originated.
func TestMultiIndexer_BeginEndBatch_DefersGlobalPasses(t *testing.T) {
	repoA := setupRepoWithTestAndIface(t, "repo-a")
	repoB := setupRepoWithTestAndIface(t, "repo-b")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())

	mi.BeginBatch()

	_, err = mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoA, Name: "repo-a"})
	require.NoError(t, err)
	_, err = mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoB, Name: "repo-b"})
	require.NoError(t, err)

	// Mid-batch: global passes should NOT have run, so EdgeTests and
	// EdgeImplements should both be absent.
	assert.Zero(t, countEdges(g, graph.EdgeTests),
		"EdgeTests should not be emitted while BeginBatch is active")
	assert.Zero(t, countEdges(g, graph.EdgeImplements),
		"EdgeImplements should not be emitted while BeginBatch is active")

	mi.EndBatch()

	assert.Greater(t, countEdges(g, graph.EdgeTests), 0,
		"EdgeTests should be emitted after EndBatch")
	assert.Greater(t, countEdges(g, graph.EdgeImplements), 0,
		"EdgeImplements should be emitted after EndBatch")
}

// TestMultiIndexer_TrackRepoCtx_NoBatch_RunsGlobalPassesInline asserts
// the default (non-batch) TrackRepoCtx path still runs the global
// derivation passes inline — ad-hoc single-track callers must not
// regress.
func TestMultiIndexer_TrackRepoCtx_NoBatch_RunsGlobalPassesInline(t *testing.T) {
	repoA := setupRepoWithTestAndIface(t, "repo-a")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())

	_, err = mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoA, Name: "repo-a"})
	require.NoError(t, err)

	// Without BeginBatch, the inline path inside IndexCtx should have
	// emitted EdgeTests and EdgeImplements already.
	assert.Greater(t, countEdges(g, graph.EdgeTests), 0,
		"non-batched TrackRepoCtx must emit EdgeTests inline")
	assert.Greater(t, countEdges(g, graph.EdgeImplements), 0,
		"non-batched TrackRepoCtx must emit EdgeImplements inline")
}

// setupForeignRepoRetargetFrontier builds the state where the scoped batch
// projection and the frontier discard disagree: two repos cold-indexed,
// repo-b's test call restubbed with its projection evicted (repo-b itself
// unchanged), then rebound by repo-a's resolver. Per-repo resolvers are
// never SetScope'd, so repo-a's ResolveAll walks the whole shared graph and
// parks repo-b/main_test.go on repo-a's frontier — a caller a scoped
// {repo-a} projection will never walk (it reads only repo-a's calls edges).
func setupForeignRepoRetargetFrontier(t *testing.T) (*MultiIndexer, graph.Store) {
	t.Helper()
	repoA := filepath.Join(t.TempDir(), "repo-a")
	require.NoError(t, os.MkdirAll(repoA, 0o755))
	writeFile(t, filepath.Join(repoA, "go.mod"), "module example.com/repo-a\n\ngo 1.22\n")
	writeFile(t, filepath.Join(repoA, "main.go"), "package main\n\nfunc Alpha() {}\n")
	repoB := filepath.Join(t.TempDir(), "repo-b")
	require.NoError(t, os.MkdirAll(repoB, 0o755))
	writeFile(t, filepath.Join(repoB, "go.mod"), "module example.com/repo-b\n\ngo 1.22\n")
	writeFile(t, filepath.Join(repoB, "main.go"), "package main\n\nfunc Beta() {}\n")
	writeFile(t, filepath.Join(repoB, "main_test.go"),
		"package main\n\nimport \"testing\"\n\nfunc TestBeta(t *testing.T) { Beta() }\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a"},
			{Path: repoB, Name: "repo-b"},
		},
	}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err = mi.IndexAll()
	require.NoError(t, err)
	require.NotNil(t,
		findEdge(g, graph.EdgeTests, "repo-b/main_test.go::TestBeta", "repo-b/main.go::Beta"),
		"fixture: cold index must project repo-b's test call")

	// Restub: evict the projection and put the call back to unresolved —
	// the post-restub graph state, with repo-b untouched on disk.
	require.True(t, g.RemoveEdge("repo-b/main_test.go::TestBeta", "repo-b/main.go::Beta", graph.EdgeTests))
	require.True(t, g.RemoveEdge("repo-b/main_test.go::TestBeta", "repo-b/main.go::Beta", graph.EdgeCalls))
	g.AddEdge(&graph.Edge{From: "repo-b/main_test.go::TestBeta", To: graph.UnresolvedMarker + "Beta",
		Kind: graph.EdgeCalls, FilePath: "repo-b/main_test.go", Line: 5})

	// repo-a's resolver rebinds it — the same call indexCtxRaw and
	// RunDeferredPasses make.
	mi.indexers["repo-a"].resolver.ResolveAll()
	require.NotNil(t,
		findEdge(g, graph.EdgeCalls, "repo-b/main_test.go::TestBeta", "repo-b/main.go::Beta"),
		"fixture: repo-a's unscoped ResolveAll must rebind repo-b's call")
	return mi, g
}

// A scoped batch projects by the repo of the calls edge but discards
// per-indexer frontiers whole, so a repo-b caller parked on repo-a's
// frontier is neither projected nor carried to the next save. The
// projection must end up either emitted or still deferred on a frontier —
// never gone.
func TestScopedGlobalPassKeepsForeignRepoRetargetFrontier(t *testing.T) {
	mi, g := setupForeignRepoRetargetFrontier(t)
	mi.runGlobalGraphPasses(context.Background(), mi.graph, map[string]struct{}{"repo-a": {}}, false)
	if findEdge(g, graph.EdgeTests, "repo-b/main_test.go::TestBeta", "repo-b/main.go::Beta") != nil {
		return // projected outright — even better than deferred
	}
	for _, idx := range mi.indexers {
		for _, f := range idx.resolver.TakeRetargetedTestCallFiles() {
			if f == "repo-b/main_test.go" {
				return // deferred — the next save's scoped pass reconciles it
			}
		}
	}
	t.Fatalf("scoped batch permanently lost repo-b's test projection: " +
		"not projected, and no retarget frontier carries repo-b/main_test.go")
}

// TestMultiIndexer_IndexAll_LinksContentDocumentsToCode verifies the
// content->code why-link pass runs on the real cold-index path: a text
// document (data_class=content) that names a code symbol gains an
// EdgeMotivates to it, ordinary Markdown prose does not, and a repeated
// global-pass run mints no duplicates.
func TestMultiIndexer_IndexAll_LinksContentDocumentsToCode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/contentlink\n\ngo 1.22\n")
	writeFile(t, filepath.Join(dir, "main.go"), `package main

func ProcessOrder() string { return "ok" }
`)
	writeFile(t, filepath.Join(dir, "spec.txt"),
		"ProcessOrder validates inventory before charging. This specification motivates ProcessOrder.\n")
	writeFile(t, filepath.Join(dir, "README.md"),
		"# Notes\n\nProcessOrder is mentioned in ordinary markdown prose.\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{{Path: dir, Name: "repo"}},
	}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTextExtractor())
	reg.Register(languages.NewMarkdownExtractor())

	g := graph.New()
	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())

	results, err := mi.IndexAll()
	require.NoError(t, err)
	require.Len(t, results, 1)

	var targetID string
	fileByNodeID := make(map[string]string)
	for _, n := range g.AllNodes() {
		fileByNodeID[n.ID] = n.FilePath
		if n.Name == "ProcessOrder" && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
			targetID = n.ID
		}
	}
	require.NotEmpty(t, targetID, "the indexed Go function must be in the graph")

	motivatesFrom := func(suffix string) int {
		count := 0
		for edge := range g.EdgesByKind(graph.EdgeMotivates) {
			if edge.To == targetID && strings.HasSuffix(fileByNodeID[edge.From], suffix) {
				count++
			}
		}
		return count
	}

	specLinks := motivatesFrom("spec.txt")
	assert.GreaterOrEqual(t, specLinks, 1,
		"indexing must link the content document that names ProcessOrder")
	assert.Zero(t, motivatesFrom("README.md"),
		"ordinary markdown prose (no data_class=content) must not be linked")
	assert.Equal(t, specLinks, countEdges(g, graph.EdgeMotivates),
		"every motivates edge must come from the content document")

	// A repeated global pass must not duplicate the why-links.
	before := countEdges(g, graph.EdgeMotivates)
	mi.runGlobalGraphPasses(context.Background(), mi.graph, nil, false)
	assert.Equal(t, before, countEdges(g, graph.EdgeMotivates),
		"re-running the global passes must not duplicate EdgeMotivates edges")
}

// Content documents must link only to symbols in their own workspace: a
// document in workspace alpha naming ProcessOrder links to the alpha
// repositories' symbols (including across repos inside alpha) but never
// to the same-named symbol in workspace beta, so beta's why-view stays
// free of alpha's document text.
func TestMultiIndexer_IndexAll_LinksContentDocumentsWithinWorkspaceOnly(t *testing.T) {
	repoDir := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/"+name+"\n\ngo 1.22\n")
		writeFile(t, filepath.Join(dir, "main.go"), `package main

func ProcessOrder() string { return "ok" }
`)
		return dir
	}
	dirA1 := repoDir("repo-a1")
	dirA2 := repoDir("repo-a2")
	dirB := repoDir("repo-b")
	// The shared name is disambiguated by naming the declaring files, as
	// the scanner requires when several symbols carry the same name.
	writeFile(t, filepath.Join(dirA1, "spec.txt"),
		"ProcessOrder (repo-a1/main.go, repo-a2/main.go) validates inventory before charging.\n")
	writeFile(t, filepath.Join(dirB, "spec.txt"),
		"ProcessOrder (repo-b/main.go) validates inventory before charging.\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: dirA1, Name: "repo-a1", Workspace: "alpha"},
			{Path: dirA2, Name: "repo-a2", Workspace: "alpha"},
			{Path: dirB, Name: "repo-b", Workspace: "beta"},
		},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTextExtractor())
	reg.Register(languages.NewMarkdownExtractor())

	g := graph.New()
	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())

	results, err := mi.IndexAll()
	require.NoError(t, err)
	require.Len(t, results, 3)

	symbolByRepo := make(map[string]string)
	fileByNodeID := make(map[string]string)
	for _, n := range g.AllNodes() {
		fileByNodeID[n.ID] = n.FilePath
		if n.Name == "ProcessOrder" && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
			for _, repo := range []string{"repo-a1", "repo-a2", "repo-b"} {
				if strings.Contains(n.FilePath, repo) {
					symbolByRepo[repo] = n.ID
				}
			}
		}
	}
	require.Len(t, symbolByRepo, 3, "every repo's ProcessOrder symbol must be in the graph")

	targetsFrom := func(repo, suffix string, kind graph.EdgeKind) []string {
		var targets []string
		for edge := range g.EdgesByKind(kind) {
			if strings.Contains(fileByNodeID[edge.From], repo) && strings.HasSuffix(fileByNodeID[edge.From], suffix) {
				targets = append(targets, edge.To)
			}
		}
		sort.Strings(targets)
		return targets
	}

	assert.Equal(t,
		[]string{symbolByRepo["repo-a1"], symbolByRepo["repo-a2"]},
		targetsFrom("repo-a1", "spec.txt", graph.EdgeMotivates),
		"alpha document links only within alpha, across both alpha repos")
	assert.Equal(t,
		[]string{symbolByRepo["repo-b"]},
		targetsFrom("repo-b", "spec.txt", graph.EdgeMotivates),
		"beta document links only within beta")
	assert.Equal(t,
		[]string{symbolByRepo["repo-a2"]},
		targetsFrom("repo-a1", "spec.txt", graph.EdgeCrossRepoMotivates),
		"the within-workspace cross-repo link keeps its cross_repo_motivates parallel")
}

// Content links must survive a code file's save lifecycle: evicting and
// re-adding the file's symbols (save, or delete + restore) must not lose
// the EdgeMotivates edges documents minted against them at full index.
func TestMultiIndexer_SaveAndRestore_KeepsContentLinks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/savelinks\n\ngo 1.22\n")
	mainGo := filepath.Join(dir, "main.go")
	writeFile(t, mainGo, "package main\n\nfunc ProcessOrder() string { return \"ok\" }\n")
	writeFile(t, filepath.Join(dir, "spec.txt"),
		"ProcessOrder validates inventory before charging.\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{{Path: dir, Name: "repo"}},
	}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTextExtractor())
	reg.Register(languages.NewMarkdownExtractor())

	g := graph.New()
	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())

	results, err := mi.IndexAll()
	require.NoError(t, err)
	require.Len(t, results, 1)

	motivatesTargets := func() []string {
		var targets []string
		for edge := range g.EdgesByKind(graph.EdgeMotivates) {
			targets = append(targets, edge.To)
		}
		sort.Strings(targets)
		return targets
	}
	fresh := motivatesTargets()
	require.NotEmpty(t, fresh, "full index must link the document to ProcessOrder")

	idx := mi.GetIndexer("repo")
	require.NotNil(t, idx)

	// Save the code file (body changed, symbol kept): its symbols are
	// evicted and re-added, which must not drop the document links.
	writeFile(t, mainGo, "package main\n\n// Charge path.\nfunc ProcessOrder() string { return \"ok\" }\n")
	require.NoError(t, idx.IndexFile(mainGo))
	assert.Equal(t, fresh, motivatesTargets(),
		"saving the code file must keep its content links")

	// Delete + restore: links must come back with the restored symbols.
	require.NoError(t, os.Remove(mainGo))
	idx.EvictFile(mainGo)
	assert.Empty(t, motivatesTargets(), "deleted file's symbols and links are gone")
	writeFile(t, mainGo, "package main\n\nfunc ProcessOrder() string { return \"ok\" }\n")
	require.NoError(t, idx.IndexFile(mainGo))
	assert.Equal(t, fresh, motivatesTargets(),
		"restoring the code file must restore its content links")
}

// contentLinkPairs collects the EdgeMotivates links and their
// cross_repo_motivates parallels as comparable from->to|kind keys.
func contentLinkPairs(g graph.Store) map[string]bool {
	out := make(map[string]bool)
	for _, kind := range []graph.EdgeKind{graph.EdgeMotivates, graph.EdgeCrossRepoMotivates} {
		for edge := range g.EdgesByKind(kind) {
			out[edge.From+"->"+edge.To+"|"+string(kind)] = true
		}
	}
	return out
}

// freshContentLinkPairs indexes the same on-disk repos from scratch in a
// new in-memory graph and returns its content links: the ground truth a
// save sequence must reproduce exactly.
func freshContentLinkPairs(t *testing.T, tmpCfg string) map[string]bool {
	t.Helper()
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTextExtractor())
	reg.Register(languages.NewMarkdownExtractor())
	g := graph.New()
	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	_, err = mi.IndexAll()
	require.NoError(t, err)
	return contentLinkPairs(g)
}

func contentLinkTestMI(t *testing.T, gc *config.GlobalConfig, store graph.Store) (*MultiIndexer, string) {
	t.Helper()
	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTextExtractor())
	reg.Register(languages.NewMarkdownExtractor())
	return NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop()), tmpCfg
}

// Saving an edited content document must rebuild its links from the new
// text: removed mentions drop, added mentions link, exactly as a fresh
// index of the final files computes them.
func TestMultiIndexer_SaveEditedDocument_MatchesFreshIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/editdoc\n\ngo 1.22\n")
	writeFile(t, filepath.Join(dir, "main.go"), `package main

func ProcessOrder() string { return "ok" }

func ValidateInvoice() string { return "ok" }
`)
	spec := filepath.Join(dir, "spec.txt")
	writeFile(t, spec, "ProcessOrder validates inventory before charging.\n")

	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "repo"}}}
	pinRepoYAMLSlugs(gc)
	g := graph.New()
	mi, tmpCfg := contentLinkTestMI(t, gc, g)
	_, err := mi.IndexAll()
	require.NoError(t, err)
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g))

	idx := mi.GetIndexer("repo")
	require.NotNil(t, idx)

	// Remove the ProcessOrder mention, add a ValidateInvoice mention.
	writeFile(t, spec, "ValidateInvoice settles completed orders.\n")
	require.NoError(t, idx.IndexFile(spec))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"edited document links must equal a fresh index")

	// Mention both again.
	writeFile(t, spec, "ProcessOrder and ValidateInvoice cooperate.\n")
	require.NoError(t, idx.IndexFile(spec))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"edited document links must equal a fresh index")
}

// A name shared by two symbols must not link on the save path either:
// with only the saved file's candidates in view, "Process" alone would
// wrongly link the saved file's Process.
func TestMultiIndexer_SaveSharedName_MatchesFreshIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/sharedname\n\ngo 1.22\n")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
	aGo := filepath.Join(dir, "pkg", "a.go")
	bGo := filepath.Join(dir, "pkg", "b.go")
	writeFile(t, aGo, "package pkg\n\nfunc Process() string { return \"a\" }\n")
	writeFile(t, bGo, "package pkg\n\ntype Worker struct{}\n\nfunc (Worker) Process() string { return \"b\" }\n")
	spec := filepath.Join(dir, "spec.txt")
	writeFile(t, spec, "Process validates inventory before charging.\n")

	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "repo"}}}
	pinRepoYAMLSlugs(gc)
	g := graph.New()
	mi, tmpCfg := contentLinkTestMI(t, gc, g)
	_, err := mi.IndexAll()
	require.NoError(t, err)
	assert.Empty(t, contentLinkPairs(g), "ambiguous bare name links nothing at fresh index")

	idx := mi.GetIndexer("repo")
	require.NotNil(t, idx)

	// Saving pkg/a.go must not manufacture the ambiguous link.
	writeFile(t, aGo, "package pkg\n\n// Charge path.\nfunc Process() string { return \"a\" }\n")
	require.NoError(t, idx.IndexFile(aGo))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"saving one of the shared-name files must not link the bare name")

	// Naming the owner selects the method; saving a.go afterwards keeps it.
	writeFile(t, spec, "Worker.Process validates inventory before charging.\n")
	require.NoError(t, idx.IndexFile(spec))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g))
	writeFile(t, aGo, "package pkg\n\n// Settlement path.\nfunc Process() string { return \"a\" }\n")
	require.NoError(t, idx.IndexFile(aGo))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"unsaved file's link survives saving the other file")

	// Naming the file selects the function.
	writeFile(t, spec, "Process validates inventory (pkg/a.go).\n")
	require.NoError(t, idx.IndexFile(spec))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g))
}

// A save that changes a name's declaration set anywhere in the workspace
// must re-judge the links already minted for that name: adding a second
// ProcessOrder makes the bare mention ambiguous, so the stale link to the
// first declaration must go; removing the duplicate again must restore
// it — exactly what a fresh index of the final files computes.
func TestMultiIndexer_SaveDuplicateDeclaration_MatchesFreshIndex(t *testing.T) {
	hasLinkTo := func(store graph.Store, name string) bool {
		for key := range contentLinkPairs(store) {
			if strings.Contains(key, "::"+name+"|") {
				return true
			}
		}
		return false
	}

	run := func(t *testing.T, store graph.Store) {
		dir := filepath.Join(t.TempDir(), "repo")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "pkg"), 0o755))
		writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/dupdecl\n\ngo 1.22\n")
		writeFile(t, filepath.Join(dir, "pkg", "a.go"),
			"package pkg\n\nfunc ProcessOrder() string { return \"a\" }\n\nfunc ValidateStock() string { return \"ok\" }\n")
		writeFile(t, filepath.Join(dir, "spec.txt"),
			"ProcessOrder validates inventory. ValidateStock checks the shelves.\n")

		gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "repo"}}}
		pinRepoYAMLSlugs(gc)
		mi, tmpCfg := contentLinkTestMI(t, gc, store)
		_, err := mi.IndexAll()
		require.NoError(t, err)
		assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(store))
		require.True(t, hasLinkTo(store, "ProcessOrder"), "fresh index links the bare mention")
		require.True(t, hasLinkTo(store, "ValidateStock"), "fresh index links the control mention")

		idx := mi.GetIndexer("repo")
		require.NotNil(t, idx)
		bGo := filepath.Join(dir, "pkg", "b.go")

		// A second ProcessOrder declaration makes the bare mention ambiguous.
		writeFile(t, bGo, "package pkg\n\nfunc ProcessOrder() string { return \"b\" }\n")
		require.NoError(t, idx.IndexFile(bGo))
		assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(store),
			"adding a duplicate declaration must drop the now-ambiguous bare link")
		assert.False(t, hasLinkTo(store, "ProcessOrder"), "stale link to the first declaration must be gone")
		assert.True(t, hasLinkTo(store, "ValidateStock"), "unrelated valid link must survive")

		// Removing the duplicate makes the bare mention unambiguous again.
		writeFile(t, bGo, "package pkg\n\nfunc OtherThing() string { return \"b\" }\n")
		require.NoError(t, idx.IndexFile(bGo))
		assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(store),
			"removing the duplicate declaration must restore the bare link")
		assert.True(t, hasLinkTo(store, "ProcessOrder"), "link to the surviving declaration must be restored")
		assert.True(t, hasLinkTo(store, "ValidateStock"), "unrelated valid link must still survive")
	}

	t.Run("memory", func(t *testing.T) { run(t, graph.New()) })
	t.Run("sqlite", func(t *testing.T) {
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()
		run(t, store)
	})
}

// The same re-judgement across a workspace boundary: a document in repo A
// linked to repo B's ProcessOrder must lose the link (and its cross-repo
// parallel) when a duplicate lands in B, and regain both when it goes.
func TestMultiIndexer_SaveDuplicateDeclarationCrossRepo_MatchesFreshIndex(t *testing.T) {
	repoDir := func(name, code string) string {
		dir := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/"+name+"\n\ngo 1.22\n")
		writeFile(t, filepath.Join(dir, "main.go"), code)
		return dir
	}
	dirA := repoDir("repo-a", "package main\n\nfunc Keep() string { return \"ok\" }\n")
	dirB := repoDir("repo-b", "package main\n\nfunc ProcessOrder() string { return \"ok\" }\n")
	writeFile(t, filepath.Join(dirA, "spec.txt"), "ProcessOrder validates inventory before charging.\n")

	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: dirA, Name: "repo-a", Workspace: "alpha"},
			{Path: dirB, Name: "repo-b", Workspace: "alpha"},
		},
	}
	g := graph.New()
	mi, tmpCfg := contentLinkTestMI(t, gc, g)
	_, err := mi.IndexAll()
	require.NoError(t, err)
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g))
	require.Len(t, contentLinkPairs(g), 2, "cross-workspace link plus its cross_repo parallel")

	otherGo := filepath.Join(dirB, "other.go")
	writeFile(t, otherGo, "package main\n\nfunc ProcessOrder() string { return \"dup\" }\n")
	require.NoError(t, mi.GetIndexer("repo-b").IndexFile(otherGo))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"duplicate in the mate repo must drop the bare link and its cross-repo parallel")
	assert.Empty(t, contentLinkPairs(g), "ambiguous bare mention links nothing, parallel included")

	writeFile(t, otherGo, "package main\n\nfunc OtherThing() string { return \"x\" }\n")
	require.NoError(t, mi.GetIndexer("repo-b").IndexFile(otherGo))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"removing the duplicate must restore the link and its parallel")
	require.Len(t, contentLinkPairs(g), 2, "link and parallel restored")
}

// A document in repo A linked to a symbol in repo B of the same workspace
// must regain its link (and cross_repo parallel) when B's code file is
// saved, and when A's document itself is saved.
func TestMultiIndexer_SaveCrossRepoWorkspace_MatchesFreshIndex(t *testing.T) {
	repoDir := func(name, code string) string {
		dir := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/"+name+"\n\ngo 1.22\n")
		writeFile(t, filepath.Join(dir, "main.go"), code)
		return dir
	}
	dirA1 := repoDir("repo-a1", "package main\n\nfunc Keep() string { return \"ok\" }\n")
	dirA2 := repoDir("repo-a2", "package main\n\nfunc ProcessOrder() string { return \"ok\" }\n")
	dirB := repoDir("repo-b", "package main\n\nfunc ProcessOrder() string { return \"ok\" }\n")
	spec := filepath.Join(dirA1, "spec.txt")
	writeFile(t, spec, "ProcessOrder in repo-a2/main.go validates inventory before charging.\n")

	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: dirA1, Name: "repo-a1", Workspace: "alpha"},
			{Path: dirA2, Name: "repo-a2", Workspace: "alpha"},
			{Path: dirB, Name: "repo-b", Workspace: "beta"},
		},
	}
	g := graph.New()
	mi, tmpCfg := contentLinkTestMI(t, gc, g)
	_, err := mi.IndexAll()
	require.NoError(t, err)
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g))

	a2Main := filepath.Join(dirA2, "main.go")
	writeFile(t, a2Main, "package main\n\n// Charge path.\nfunc ProcessOrder() string { return \"ok\" }\n")
	require.NoError(t, mi.GetIndexer("repo-a2").IndexFile(a2Main))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"saving repo B's code file restores repo A's document link and its cross-repo parallel")

	writeFile(t, spec, "ProcessOrder in repo-a2/main.go validates charges before inventory.\n")
	require.NoError(t, mi.GetIndexer("repo-a1").IndexFile(spec))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(g),
		"saving repo A's document relinks across the workspace, not into beta")
}

// After saves, closing and reopening the SQLite store must keep the
// content links (the disk-backed path, not just in-memory state).
func TestMultiIndexer_SaveRestartKeepsContentLinks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/restart\n\ngo 1.22\n")
	mainGo := filepath.Join(dir, "main.go")
	writeFile(t, mainGo, "package main\n\nfunc ProcessOrder() string { return \"ok\" }\n")
	spec := filepath.Join(dir, "spec.txt")
	writeFile(t, spec, "ProcessOrder validates inventory before charging.\n")

	dbPath := filepath.Join(t.TempDir(), "g.sqlite")
	store, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)

	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "repo"}}}
	pinRepoYAMLSlugs(gc)
	mi, _ := contentLinkTestMI(t, gc, store)
	_, err = mi.IndexAll()
	require.NoError(t, err)

	idx := mi.GetIndexer("repo")
	require.NotNil(t, idx)
	writeFile(t, mainGo, "package main\n\n// Charge path.\nfunc ProcessOrder() string { return \"ok\" }\n")
	require.NoError(t, idx.IndexFile(mainGo))
	writeFile(t, spec, "ProcessOrder validates charges before inventory.\n")
	require.NoError(t, idx.IndexFile(spec))

	want := contentLinkPairs(store)
	require.NotEmpty(t, want, "saves must have minted the content link")
	require.NoError(t, store.Close())

	reopened, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	assert.Equal(t, want, contentLinkPairs(reopened),
		"content links must survive a store restart")
}

// A name whose first camel-case word is a single letter (xOffset) must be
// found by the content-index lookup on the save path: the lowered query
// keeps it as one FTS token instead of dropping the one-letter prefix.
func TestMultiIndexer_SaveCamelCaseSingleLetterPrefix_MatchesFreshIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/xoffset\n\ngo 1.22\n")
	mainGo := filepath.Join(dir, "main.go")
	writeFile(t, mainGo, "package main\n\nfunc xOffset() int { return 1 }\n")
	writeFile(t, filepath.Join(dir, "spec.txt"), "xOffset shifts the page origin.\n")

	dbPath := filepath.Join(t.TempDir(), "g.sqlite")
	store, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "repo"}}}
	pinRepoYAMLSlugs(gc)
	mi, tmpCfg := contentLinkTestMI(t, gc, store)
	_, err = mi.IndexAll()
	require.NoError(t, err)
	fresh := freshContentLinkPairs(t, tmpCfg)
	require.NotEmpty(t, fresh, "fresh index links the document to xOffset")
	assert.Equal(t, fresh, contentLinkPairs(store))

	writeFile(t, mainGo, "package main\n\n// Charge path.\nfunc xOffset() int { return 1 }\n")
	require.NoError(t, mi.GetIndexer("repo").IndexFile(mainGo))
	assert.Equal(t, freshContentLinkPairs(t, tmpCfg), contentLinkPairs(store),
		"saving the code file must restore the link found through the content index")
}

// The surviving discard, pinned: a full-coverage batch projection is
// graph-wide, so every per-repo frontier must be empty afterwards — the
// perf win of the cold-path discard, without the unsafe scoped case.
func TestFullCoverageGlobalPassDiscardsAllRetargetFrontiers(t *testing.T) {
	mi, g := setupForeignRepoRetargetFrontier(t)
	mi.runGlobalGraphPasses(context.Background(), mi.graph, nil, false)
	if findEdge(g, graph.EdgeTests, "repo-b/main_test.go::TestBeta", "repo-b/main.go::Beta") == nil {
		t.Fatalf("full-coverage batch must project the rebound test call")
	}
	for prefix, idx := range mi.indexers {
		if files := idx.resolver.TakeRetargetedTestCallFiles(); len(files) != 0 {
			t.Fatalf("full-coverage batch left %d file(s) parked on %s's frontier: %v",
				len(files), prefix, files)
		}
	}
}
