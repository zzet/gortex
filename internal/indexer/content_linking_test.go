//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"iter"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/resolver"
)

func TestContentLinkEdgeBudget(t *testing.T) {
	require.Equal(t, 2000, contentLinkEdgeBudget(0))
	require.Equal(t, 2000, contentLinkEdgeBudget(10000), "10% (1000) is below the 2000 floor")
	require.Equal(t, 5000, contentLinkEdgeBudget(50000), "10% of live edges above the floor")
}

type allNodesCountingGraph struct {
	*graph.Graph
	allNodesCalls int
}

func (g *allNodesCountingGraph) AllNodes() []*graph.Node {
	g.allNodesCalls++
	return g.Graph.AllNodes()
}

func contentLinkFixture() *graph.Graph {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "repoA/pkg/a.go::SharedSymbol", Kind: graph.KindFunction, Name: "SharedSymbol", FilePath: "repoA/pkg/a.go", RepoPrefix: "repoA"},
		{ID: "repoB/pkg/b.go::SharedSymbol", Kind: graph.KindMethod, Name: "SharedSymbol", QualName: "Worker.SharedSymbol", FilePath: "repoB/pkg/b.go", RepoPrefix: "repoB"},
		{ID: "repoA/spec.txt::doc:0", Kind: graph.KindDoc, FilePath: "repoA/spec.txt", RepoPrefix: "repoA",
			Meta: map[string]any{"data_class": "content", "section_text": "SharedSymbol explains the integration."}},
	}, nil)
	return g
}

func contentLinkTargets(g graph.Store, kind graph.EdgeKind) []string {
	var targets []string
	for edge := range g.EdgesByKind(kind) {
		if edge.From == "repoA/spec.txt::doc:0" {
			targets = append(targets, edge.To)
		}
	}
	sort.Strings(targets)
	return targets
}

func TestContentLinkingAndGlobalPassAvoidAllNodesWithCrossRepoParity(t *testing.T) {
	cfg := config.Default().Index
	newIndexer := func(store graph.Store) *Indexer {
		idx := New(store, parser.NewRegistry(), cfg, zap.NewNop())
		idx.repoPrefix = "repoA"
		return idx
	}

	// The direct path scopes the name index to the indexer's own
	// repository, so the repoA document links only the repoA symbol.
	baseline := contentLinkFixture()
	newIndexer(baseline).linkContentToCode()
	want := contentLinkTargets(baseline, graph.EdgeMotivates)
	require.Equal(t, []string{
		"repoA/pkg/a.go::SharedSymbol",
	}, want)

	counting := &allNodesCountingGraph{Graph: contentLinkFixture()}
	newIndexer(counting).linkContentToCode()
	require.Zero(t, counting.allNodesCalls)
	require.Equal(t, want, contentLinkTargets(counting, graph.EdgeMotivates))

	// A workspace-scoped holder covering both repositories (as the global
	// pass supplies for same-workspace repos) retains the cross-repository
	// link and its cross_repo_motivates parallel. The shared name needs
	// its owner named in the text to disambiguate: "Worker.SharedSymbol"
	// selects the repoB method, not the repoA function.
	global := &allNodesCountingGraph{Graph: contentLinkFixture()}
	if doc := global.GetNode("repoA/spec.txt::doc:0"); doc != nil {
		doc.Meta["section_text"] = "Worker.SharedSymbol explains the integration."
	}
	newIndexer(global).linkContentToCodeIndexed(global, &lazySymbolNameIndex{
		repoPrefixes: map[string]bool{"repoA": true, "repoB": true},
	})
	resolver.DetectCrossRepoEdges(global)
	require.Zero(t, global.allNodesCalls, "the automatic global cold path must never request a node snapshot")
	require.Equal(t, []string{
		"repoB/pkg/b.go::SharedSymbol",
	}, contentLinkTargets(global, graph.EdgeMotivates))
	require.Equal(t, []string{"repoB/pkg/b.go::SharedSymbol"},
		contentLinkTargets(global, graph.EdgeCrossRepoMotivates),
		"within-workspace name union must retain cross-repository content links")
}

func TestLinkContentToCode(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "pkg/order.go::ProcessOrder", Kind: graph.KindFunction, Name: "ProcessOrder", FilePath: "pkg/order.go"},
		{ID: "deck.pptx::doc:slide-1", Kind: graph.KindDoc, FilePath: "deck.pptx",
			Meta: map[string]any{"data_class": "content", "asset_kind": "slide",
				"section_text": "This deck explains why ProcessOrder validates inventory before charging."}},
		// Markdown prose has no data_class — it must NOT be linked by the content pass.
		{ID: "README.md::doc:intro", Kind: graph.KindDoc, FilePath: "README.md",
			Meta: map[string]any{"asset_kind": "markdown_section", "section_text": "ProcessOrder is the core."}},
	}, nil)

	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.linkContentToCode()

	var motivates []*graph.Edge
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeMotivates {
			motivates = append(motivates, e)
		}
	}
	require.Len(t, motivates, 1, "the content chunk links; markdown prose (no data_class) does not")
	require.Equal(t, "deck.pptx::doc:slide-1", motivates[0].From)
	require.Equal(t, "pkg/order.go::ProcessOrder", motivates[0].To)
	require.Equal(t, graph.OriginTextMatched, motivates[0].Origin)
	require.Equal(t, "lexical", motivates[0].Meta["signal"])
}

// symbolIndexCountingGraph counts the two expensive inputs of the
// content linker: symbol-name index builds (NodeIDNamesByKindsSeq drives
// SymbolNameIndex) and EdgeCount reads (which size the edge budget).
type symbolIndexCountingGraph struct {
	*graph.Graph
	seqCalls   int
	edgeCounts int
}

func (g *symbolIndexCountingGraph) NodeIDNamesByKindsSeq(repoPrefix string, kinds ...graph.NodeKind) iter.Seq[graph.NodeIDName] {
	g.seqCalls++
	return g.Graph.NodeIDNamesByKindsSeq(repoPrefix, kinds...)
}

func (g *symbolIndexCountingGraph) EdgeCount() int {
	g.edgeCounts++
	return g.Graph.EdgeCount()
}

// A repository with no content chunks must not pay for the symbol-name
// index or the edge budget at all: both are built lazily on the first
// non-empty content body (PR #3337 review).
func TestLinkContentToCodeSkipsNameIndexWithoutContent(t *testing.T) {
	g := &symbolIndexCountingGraph{Graph: graph.New()}
	g.AddBatch([]*graph.Node{
		{ID: "pkg/order.go::ProcessOrder", Kind: graph.KindFunction, Name: "ProcessOrder", FilePath: "pkg/order.go"},
	}, nil)

	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.linkContentToCode()

	require.Zero(t, g.seqCalls, "no content chunks: the symbol-name index must not be built")
	require.Zero(t, g.edgeCounts, "no content chunks: the edge budget must not be computed")
	require.Zero(t, countEdges(g, graph.EdgeMotivates))
}

// With content present the index is built lazily exactly once and reused
// across chunks, and the links are still minted.
func TestLinkContentToCodeBuildsNameIndexOnceForContent(t *testing.T) {
	g := &symbolIndexCountingGraph{Graph: graph.New()}
	g.AddBatch([]*graph.Node{
		{ID: "pkg/order.go::ProcessOrder", Kind: graph.KindFunction, Name: "ProcessOrder", FilePath: "pkg/order.go"},
		{ID: "pkg/stock.go::ValidateStock", Kind: graph.KindFunction, Name: "ValidateStock", FilePath: "pkg/stock.go"},
		{ID: "spec.txt::doc:0", Kind: graph.KindDoc, FilePath: "spec.txt",
			Meta: map[string]any{"data_class": "content", "section_text": "ProcessOrder validates inventory."}},
		{ID: "notes.txt::doc:0", Kind: graph.KindDoc, FilePath: "notes.txt",
			Meta: map[string]any{"data_class": "content", "section_text": "ValidateStock checks the shelves."}},
	}, nil)

	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.linkContentToCode()

	require.Equal(t, 1, g.seqCalls, "the symbol-name index must be built lazily once, not per chunk")
	require.Equal(t, 2, countEdges(g, graph.EdgeMotivates), "both content chunks must link to the symbols they name")
}

type fileNodesCountingGraph struct {
	*graph.Graph
	fileNodesCalls int
}

func (g *fileNodesCountingGraph) GetFileNodesByPaths(paths []string) map[string][]*graph.Node {
	g.fileNodesCalls++
	return g.Graph.GetFileNodesByPaths(paths)
}

// A save in a repository with no content documents must exit before any
// per-save name work: no saved-file node reads, no symbol index.
func TestRelinkContentToFiles_SkipsWorkWithoutDocuments(t *testing.T) {
	g := &fileNodesCountingGraph{Graph: graph.New()}
	g.AddBatch([]*graph.Node{
		{ID: "main.go::ProcessOrder", Kind: graph.KindFunction, Name: "ProcessOrder", FilePath: "main.go"},
	}, nil)

	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.relinkContentToFiles([]string{"main.go"}, []string{"main.go"}, nil)

	require.Zero(t, g.fileNodesCalls, "no content documents: saved-file nodes must not even be read")
}

// The save path budget is what remains after the content links already in
// the graph: an exhausted budget adds nothing, a one-edge remainder adds
// at most one new link.
func TestRelinkContentToFiles_RespectsExistingBudget(t *testing.T) {
	fixture := func(filler int) *graph.Graph {
		nodes := []*graph.Node{
			{ID: "main.go::ProcessOrder", Kind: graph.KindFunction, Name: "ProcessOrder", FilePath: "main.go"},
			{ID: "main.go::SecondSymbol", Kind: graph.KindFunction, Name: "SecondSymbol", FilePath: "main.go"},
			{ID: "main.go::Filler", Kind: graph.KindFunction, Name: "Filler", FilePath: "main.go"},
			{ID: "spec.txt::doc:0", Kind: graph.KindDoc, FilePath: "spec.txt",
				Meta: map[string]any{"data_class": "content", "section_text": "ProcessOrder and SecondSymbol cooperate."}},
		}
		var edges []*graph.Edge
		for i := 0; i < filler; i++ {
			id := fmt.Sprintf("filler%d.txt::doc:0", i)
			nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindDoc,
				FilePath: fmt.Sprintf("filler%d.txt", i),
				Meta:     map[string]any{"data_class": "content", "section_text": "Filler"}})
			edges = append(edges, &graph.Edge{From: id, To: "main.go::Filler", Kind: graph.EdgeMotivates})
		}
		g := graph.New()
		g.AddBatch(nodes, edges)
		return g
	}
	specLinks := func(g graph.Store) int {
		n := 0
		for edge := range g.EdgesByKind(graph.EdgeMotivates) {
			if edge.From == "spec.txt::doc:0" {
				n++
			}
		}
		return n
	}

	// contentLinkEdgeBudget floors at 2000: 2000 existing content links
	// exhaust it entirely.
	g := fixture(2000)
	New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop()).relinkContentToFiles([]string{"main.go"}, []string{"main.go"}, nil)
	require.Zero(t, specLinks(g), "exhausted budget: relink must add nothing")

	// One edge of budget remains: at most one of the two candidate links.
	g = fixture(1999)
	New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop()).relinkContentToFiles([]string{"main.go"}, []string{"main.go"}, nil)
	require.Equal(t, 1, specLinks(g), "one remaining budget edge: relink adds at most one new link")
}

// A save also touches the files whose calls end in the saved one. Their names keep
// their declarations, so the documents aren't searched for them.
func TestRelinkContentToFiles_LooksUpOnlySavedNames(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "main.go::ProcessOrder", Kind: graph.KindFunction, Name: "ProcessOrder", FilePath: "main.go"},
		{ID: "caller.go::SecondSymbol", Kind: graph.KindFunction, Name: "SecondSymbol", FilePath: "caller.go"},
		{ID: "spec.txt::doc:0", Kind: graph.KindDoc, FilePath: "spec.txt",
			Meta: map[string]any{"data_class": "content", "section_text": "ProcessOrder and SecondSymbol cooperate."}},
	}, nil)
	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.NewNop())
	links := func() (targets []string) {
		for edge := range g.EdgesByKind(graph.EdgeMotivates) {
			targets = append(targets, edge.To)
		}
		sort.Strings(targets)
		return targets
	}

	idx.relinkContentToFiles([]string{"caller.go", "main.go"}, []string{"main.go"}, nil)
	require.Equal(t, []string{"main.go::ProcessOrder"}, links())

	// A saved document is read again for every name.
	idx.relinkContentToFiles([]string{"spec.txt"}, nil, nil)
	require.Equal(t, []string{"caller.go::SecondSymbol", "main.go::ProcessOrder"}, links())
}
