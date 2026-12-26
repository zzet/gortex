package dataflow

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func newGraphWithNodes(ids ...string) *graph.Graph {
	g := graph.New()
	for _, id := range ids {
		g.AddNode(&graph.Node{
			ID:       id,
			Kind:     graph.KindFunction,
			Name:     id,
			FilePath: "test.go",
		})
	}
	return g
}

func addEdge(g *graph.Graph, kind graph.EdgeKind, from, to string) {
	g.AddEdge(&graph.Edge{
		From:     from,
		To:       to,
		Kind:     kind,
		FilePath: "test.go",
		Origin:   graph.OriginASTResolved,
	})
}

func TestEngine_FlowBetween_Direct(t *testing.T) {
	g := newGraphWithNodes("A", "B")
	addEdge(g, graph.EdgeValueFlow, "A", "B")
	e := New(g)
	paths := e.FlowBetween("A", "B", 0, 0)
	if len(paths) != 1 {
		t.Fatalf("expected 1 path, got %d", len(paths))
	}
	if paths[0].Length() != 1 || paths[0].IDs[0] != "A" || paths[0].IDs[1] != "B" {
		t.Errorf("unexpected path: %+v", paths[0])
	}
	if paths[0].Confidence <= 0 || paths[0].Confidence > 1 {
		t.Errorf("confidence out of range: %v", paths[0].Confidence)
	}
}

func TestEngine_FlowBetween_MultiHop(t *testing.T) {
	g := newGraphWithNodes("A", "B", "C", "D")
	addEdge(g, graph.EdgeValueFlow, "A", "B")
	addEdge(g, graph.EdgeArgOf, "B", "C")
	addEdge(g, graph.EdgeReturnsTo, "C", "D")
	e := New(g)
	paths := e.FlowBetween("A", "D", 0, 0)
	if len(paths) != 1 {
		t.Fatalf("expected 1 path, got %d: %+v", len(paths), paths)
	}
	if paths[0].Length() != 3 {
		t.Errorf("unexpected length: %d", paths[0].Length())
	}
}

func TestEngine_FlowBetween_NoPath(t *testing.T) {
	g := newGraphWithNodes("A", "B", "C")
	addEdge(g, graph.EdgeValueFlow, "A", "B")
	e := New(g)
	paths := e.FlowBetween("A", "C", 0, 0)
	if len(paths) != 0 {
		t.Errorf("expected no paths, got %+v", paths)
	}
}

func TestEngine_FlowBetween_DepthBound(t *testing.T) {
	// 5-hop chain: A → B → C → D → E → F
	g := newGraphWithNodes("A", "B", "C", "D", "E", "F")
	addEdge(g, graph.EdgeValueFlow, "A", "B")
	addEdge(g, graph.EdgeValueFlow, "B", "C")
	addEdge(g, graph.EdgeValueFlow, "C", "D")
	addEdge(g, graph.EdgeValueFlow, "D", "E")
	addEdge(g, graph.EdgeValueFlow, "E", "F")
	e := New(g)
	paths := e.FlowBetween("A", "F", 3, 0)
	if len(paths) != 0 {
		t.Errorf("max_depth=3 should not reach F at hop 5, got %+v", paths)
	}
	paths = e.FlowBetween("A", "F", 5, 0)
	if len(paths) != 1 {
		t.Errorf("max_depth=5 should reach F, got %+v", paths)
	}
}

func TestEngine_FlowBetween_MultiplePaths(t *testing.T) {
	// Diamond:  A → B → D
	//           A → C → D
	g := newGraphWithNodes("A", "B", "C", "D")
	addEdge(g, graph.EdgeValueFlow, "A", "B")
	addEdge(g, graph.EdgeValueFlow, "B", "D")
	addEdge(g, graph.EdgeValueFlow, "A", "C")
	addEdge(g, graph.EdgeValueFlow, "C", "D")
	e := New(g)
	paths := e.FlowBetween("A", "D", 0, 0)
	if len(paths) != 2 {
		t.Fatalf("expected 2 paths through diamond, got %d: %+v", len(paths), paths)
	}
}

func TestEngine_FlowBetween_IgnoresNonDataflow(t *testing.T) {
	g := newGraphWithNodes("A", "B")
	// Calls is not a dataflow edge; the BFS must skip it.
	addEdge(g, graph.EdgeCalls, "A", "B")
	e := New(g)
	if got := e.FlowBetween("A", "B", 0, 0); len(got) != 0 {
		t.Errorf("expected no paths on call-only graph, got %+v", got)
	}
}

func TestEngine_FlowBetween_SelfPath(t *testing.T) {
	g := newGraphWithNodes("A")
	e := New(g)
	paths := e.FlowBetween("A", "A", 0, 0)
	if len(paths) != 1 || len(paths[0].IDs) != 1 {
		t.Errorf("expected one trivial self-path, got %+v", paths)
	}
}

func TestEngine_TaintPaths_PatternMatch(t *testing.T) {
	g := graph.New()
	addNamedFunc := func(id, name string) {
		g.AddNode(&graph.Node{
			ID:       id,
			Kind:     graph.KindFunction,
			Name:     name,
			FilePath: "test.go",
		})
	}
	addNamedFunc("pkg.GetEnv", "GetEnv")
	addNamedFunc("pkg.Mid", "mid")
	addNamedFunc("pkg.DBQuery", "DBQuery")
	addEdge(g, graph.EdgeValueFlow, "pkg.GetEnv", "pkg.Mid")
	addEdge(g, graph.EdgeArgOf, "pkg.Mid", "pkg.DBQuery")

	e := New(g)
	src := ParsePattern("name:Env")
	sink := ParsePattern("name:Query")
	findings := e.TaintPaths(src, sink, 0, 0)
	if len(findings) != 1 {
		t.Fatalf("expected 1 finding, got %d: %+v", len(findings), findings)
	}
	f := findings[0]
	if f.Source.ID != "pkg.GetEnv" || f.Sink.ID != "pkg.DBQuery" {
		t.Errorf("unexpected pair: %s → %s", f.Source.ID, f.Sink.ID)
	}
	if len(f.Paths) == 0 {
		t.Errorf("path missing on finding")
	}
}

func TestEngine_TaintPaths_RanksByLength(t *testing.T) {
	g := graph.New()
	for _, name := range []string{"src1", "src2", "mid", "sink"} {
		g.AddNode(&graph.Node{
			ID: name, Kind: graph.KindFunction, Name: name, FilePath: "t.go",
		})
	}
	// src1 → sink (1 hop)
	addEdge(g, graph.EdgeValueFlow, "src1", "sink")
	// src2 → mid → sink (2 hops)
	addEdge(g, graph.EdgeValueFlow, "src2", "mid")
	addEdge(g, graph.EdgeValueFlow, "mid", "sink")

	e := New(g)
	src := ParsePattern("name:src")
	sink := ParsePattern("exact:sink")
	findings := e.TaintPaths(src, sink, 0, 0)
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings, got %d", len(findings))
	}
	if findings[0].Source.ID != "src1" {
		t.Errorf("expected src1 first (1 hop), got %s", findings[0].Source.ID)
	}
}

func TestParsePattern_Combined(t *testing.T) {
	p := ParsePattern("name:foo kind:method")
	if p.Empty() {
		t.Fatal("pattern should match")
	}
	matchNode := func(name string, kind graph.NodeKind) bool {
		return p.matches(&graph.Node{Name: name, Kind: kind})
	}
	if !matchNode("foobar", graph.KindMethod) {
		t.Error("foobar method should match")
	}
	if matchNode("foobar", graph.KindFunction) {
		t.Error("function should not match kind:method clause")
	}
	if matchNode("baz", graph.KindMethod) {
		t.Error("baz should not match name:foo clause")
	}
}

func TestParsePattern_Exact(t *testing.T) {
	p := ParsePattern("exact:Foo")
	matchNode := func(name string) bool {
		return p.matches(&graph.Node{Name: name, Kind: graph.KindFunction})
	}
	if !matchNode("Foo") {
		t.Error("exact match must hit Foo")
	}
	if matchNode("FooBar") {
		t.Error("exact match must not hit FooBar")
	}
}

func TestParsePattern_Path(t *testing.T) {
	p := ParsePattern("path:cmd/ name:main")
	matchNode := func(name, path string) bool {
		return p.matches(&graph.Node{Name: name, FilePath: path, Kind: graph.KindFunction})
	}
	if !matchNode("main", "cmd/server/main.go") {
		t.Error("cmd/server/main.go::main should match")
	}
	if matchNode("main", "internal/server/main.go") {
		t.Error("internal path should not match cmd/ prefix")
	}
}

// Which paths fill maxPaths must not depend on the order the store holds the
// edges in: rewriting a file can change it.
func TestEngine_FlowBetween_MaxPathsIgnoresStoredEdgeOrder(t *testing.T) {
	mids := []string{"M1", "M2", "M3", "M4"}
	flow := func(mids []string) [][]string {
		g := newGraphWithNodes("A", "Z", "M1", "M2", "M3", "M4")
		for _, m := range mids {
			addEdge(g, graph.EdgeValueFlow, "A", m)
			addEdge(g, graph.EdgeValueFlow, m, "Z")
		}
		var ids [][]string
		for _, p := range New(g).FlowBetween("A", "Z", 0, 2) {
			ids = append(ids, p.IDs)
		}
		return ids
	}

	want := [][]string{{"A", "M1", "Z"}, {"A", "M2", "Z"}}
	if got := flow(mids); !reflect.DeepEqual(got, want) {
		t.Errorf("paths = %v, want %v", got, want)
	}
	slices.Reverse(mids)
	if got := flow(mids); !reflect.DeepEqual(got, want) {
		t.Errorf("paths with the edges stored in reverse = %v, want %v", got, want)
	}
}

type countingStore struct {
	graph.Store
	out, in int
	onRead  func(reads int)
}

func (c *countingStore) GetOutEdges(id string) []*graph.Edge {
	c.out++
	if c.onRead != nil {
		c.onRead(c.out + c.in)
	}
	return c.Store.GetOutEdges(id)
}

func (c *countingStore) GetInEdges(id string) []*graph.Edge {
	c.in++
	if c.onRead != nil {
		c.onRead(c.out + c.in)
	}
	return c.Store.GetInEdges(id)
}

func layeredGraph(layers, width int) *graph.Graph {
	g := newGraphWithNodes("source", "sink")
	previous := []string{"source"}
	for layer := range layers {
		var current []string
		for i := range width {
			id := fmt.Sprintf("n%d_%d", layer, i)
			g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: "test.go"})
			for _, from := range previous {
				addEdge(g, graph.EdgeValueFlow, from, id)
			}
			current = append(current, id)
		}
		previous = current
	}
	return g
}

func TestEngine_FlowBetween_UnreachableSinkDoesNotEnumerateRoutes(t *testing.T) {
	store := &countingStore{Store: layeredGraph(8, 4)}

	if got := New(store).FlowBetween("source", "sink", 0, 0); len(got) != 0 {
		t.Fatalf("paths = %v, want none", got)
	}
	if reads := store.out + store.in; reads > 40 {
		t.Errorf("store reads = %d, want at most one per node", reads)
	}
}

func TestEngine_FlowBetween_CancelledContextEndsSearch(t *testing.T) {
	g := layeredGraph(8, 4)
	for i := range 4 {
		addEdge(g, graph.EdgeValueFlow, fmt.Sprintf("n7_%d", i), "sink")
	}
	for _, budget := range []int{0, defaultReadBudget} {
		for _, stopAfter := range []int{0, 1, 2, 5, 20} {
			ctx, cancel := context.WithCancel(context.Background())
			store := &countingStore{Store: g, onRead: func(reads int) {
				if reads == stopAfter {
					cancel()
				}
			}}
			engine := New(store)
			engine.readBudget = budget
			if stopAfter == 0 {
				cancel()
			}
			paths, err := engine.FlowBetweenWithTier(ctx, "source", "sink", 9, 100000, "")
			cancel()
			if !errors.Is(err, context.Canceled) || paths != nil {
				t.Errorf("budget %d stop after %d: paths = %d, err = %v", budget, stopAfter, len(paths), err)
			}
			if reads := store.out + store.in; reads != stopAfter {
				t.Errorf("budget %d stop after %d: store reads = %d", budget, stopAfter, reads)
			}
		}
	}
}

func TestEngine_TaintPaths_CancelledContextEndsSweep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &countingStore{Store: layeredGraph(8, 4), onRead: func(int) { cancel() }}

	findings, err := New(store).TaintPathsWithTier(ctx, ParsePattern("name:n0_"), ParsePattern("exact:sink"), 0, 0, "")
	if !errors.Is(err, context.Canceled) || findings != nil {
		t.Errorf("findings = %v, err = %v", findings, err)
	}
}

func TestEngine_TaintPaths_SharesReadsAcrossPairs(t *testing.T) {
	g := layeredGraph(6, 4)
	store := &countingStore{Store: g}

	if got := New(store).TaintPaths(ParsePattern("name:n0_"), ParsePattern("exact:sink"), 0, 0); len(got) != 0 {
		t.Fatalf("findings = %v, want none", got)
	}
	if reads, limit := store.out+store.in, g.NodeCount()+1; reads > limit {
		t.Errorf("store reads = %d, want at most %d", reads, limit)
	}
}

func TestEngine_FlowBetween_HubSinkIsNotWalkedBeyondItsCallers(t *testing.T) {
	g := newGraphWithNodes("source", "middle", "sink")
	addEdge(g, graph.EdgeValueFlow, "source", "middle")
	for i := range 100 {
		id := fmt.Sprintf("caller%d", i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: "test.go"})
		addEdge(g, graph.EdgeArgOf, id, "sink")
	}
	store := &countingStore{Store: g}
	engine := New(store)
	engine.readBudget = 0

	if got := engine.FlowBetween("source", "sink", 0, 0); len(got) != 0 {
		t.Fatalf("paths = %v, want none", got)
	}
	if reads := store.out + store.in; reads > 3 {
		t.Errorf("store reads = %d, want at most 3", reads)
	}
}

func TestEngine_FlowBetween_WithinBudgetReadsNoInEdges(t *testing.T) {
	g := layeredGraph(4, 4)
	for i := range 4 {
		addEdge(g, graph.EdgeValueFlow, fmt.Sprintf("n3_%d", i), "sink")
	}
	store := &countingStore{Store: g}

	got := New(store).FlowBetween("source", "sink", 0, 0)
	want := exhaustiveFlow(g, "source", "sink", 0, 0, "")
	if len(want) != DefaultMaxPaths || !reflect.DeepEqual(got, want) {
		t.Errorf("paths = %v, want %v", got, want)
	}
	if store.in != 0 {
		t.Errorf("in-edge reads = %d, want none", store.in)
	}
}

func exhaustiveFlow(g graph.Store, sourceID, sinkID string, maxDepth, maxPaths int, minTier string) []Path {
	if sourceID == sinkID {
		return []Path{{IDs: []string{sourceID}, Confidence: 1}}
	}
	if maxDepth <= 0 {
		maxDepth = DefaultMaxDepth
	}
	if maxPaths <= 0 {
		maxPaths = DefaultMaxPaths
	}
	var paths []Path
	visited := map[string]bool{sourceID: true}
	ids := []string{sourceID}
	var steps []EdgeStep
	var dfs func(string, int)
	dfs = func(nodeID string, depth int) {
		if len(paths) >= maxPaths || depth >= maxDepth {
			return
		}
		out := slices.DeleteFunc(g.GetOutEdges(nodeID), func(ed *graph.Edge) bool {
			return !graph.IsDataflowKind(ed.Kind)
		})
		query.SortEdgesForPage(out)
		for _, ed := range out {
			origin := edgeOrigin(ed)
			if visited[ed.To] || (minTier != "" && !graph.MeetsMinTier(origin, minTier)) {
				continue
			}
			step := EdgeStep{From: ed.From, To: ed.To, Kind: string(ed.Kind), Origin: origin, Tier: graph.ResolvedBy(origin)}
			if ed.To == sinkID {
				edges := append(slices.Clone(steps), step)
				paths = append(paths, Path{IDs: append(slices.Clone(ids), ed.To), Edges: edges, Confidence: confidenceFromEdges(edges)})
				if len(paths) >= maxPaths {
					return
				}
				continue
			}
			visited[ed.To] = true
			ids, steps = append(ids, ed.To), append(steps, step)
			dfs(ed.To, depth+1)
			ids, steps = ids[:len(ids)-1], steps[:len(steps)-1]
			delete(visited, ed.To)
		}
	}
	dfs(sourceID, 0)
	rankPaths(paths)
	if len(paths) > maxPaths {
		paths = paths[:maxPaths]
	}
	return paths
}

func randomFlowGraph(rng *rand.Rand) (*graph.Graph, []string) {
	ids := make([]string, 3+rng.IntN(8))
	for i := range ids {
		ids[i] = fmt.Sprintf("v%d", i)
	}
	g := newGraphWithNodes(ids...)
	kinds := []graph.EdgeKind{graph.EdgeValueFlow, graph.EdgeArgOf, graph.EdgeReturnsTo, graph.EdgeCalls}
	origins := []string{graph.OriginLSPResolved, graph.OriginASTResolved, graph.OriginASTInferred, graph.OriginTextMatched}
	for i := range rng.IntN(4 * len(ids)) {
		g.AddEdge(&graph.Edge{
			From:     ids[rng.IntN(len(ids))],
			To:       ids[rng.IntN(len(ids))],
			Kind:     kinds[rng.IntN(len(kinds))],
			Origin:   origins[rng.IntN(len(origins))],
			FilePath: "test.go",
			Line:     i,
		})
	}
	return g, ids
}

func TestEngine_FlowBetween_MatchesExhaustiveSearch(t *testing.T) {
	tiers := []string{"", graph.OriginASTInferred, graph.OriginASTResolved}
	for seed := range uint64(400) {
		rng := rand.New(rand.NewPCG(seed, 1))
		g, ids := randomFlowGraph(rng)
		sink := ids[rng.IntN(len(ids))]
		for _, minTier := range tiers {
			for maxDepth := 0; maxDepth <= len(ids); maxDepth++ {
				for _, maxPaths := range []int{0, 1, 3} {
					search := New(g).newFlowSearch(context.Background(), minTier)
					search.readBudget = len(ids)
					walk := newSinkWalk(sink)
					for _, source := range ids {
						want := exhaustiveFlow(g, source, sink, maxDepth, maxPaths, minTier)
						for _, budget := range []int{0, 2} {
							engine := New(g)
							engine.readBudget = budget
							got, err := engine.FlowBetweenWithTier(context.Background(), source, sink, maxDepth, maxPaths, minTier)
							if err != nil || !reflect.DeepEqual(got, want) {
								t.Fatalf("seed %d %s->%s depth %d paths %d tier %q budget %d: got %v (%v), want %v", seed, source, sink, maxDepth, maxPaths, minTier, budget, got, err, want)
							}
						}
						depth := maxDepth
						if depth == 0 {
							depth = DefaultMaxDepth
						}
						shared, err := search.paths(source, walk, depth, max(maxPaths, 1))
						want = exhaustiveFlow(g, source, sink, depth, max(maxPaths, 1), minTier)
						if err != nil || !reflect.DeepEqual(shared, want) {
							t.Fatalf("seed %d shared %s->%s depth %d paths %d tier %q: got %v (%v), want %v", seed, source, sink, depth, maxPaths, minTier, shared, err, want)
						}
					}
				}
			}
		}
	}
}
