package graph

import (
	"strconv"
	"testing"
)

func TestIncomingEdgeIndexPromotesAndPreservesMutations(t *testing.T) {
	g := New()
	const target = "repo/main.go::callee"
	shard := g.shardFor(target)
	edge := func(i int) *Edge {
		return &Edge{From: "repo/main.go::caller" + strconv.Itoa(i), To: target, Kind: EdgeCalls}
	}
	for i := 0; i < 4; i++ {
		g.AddEdge(edge(i))
	}
	if shard.inEdgeIdx[target] != nil {
		t.Fatal("small incoming bucket allocated a position map")
	}
	replacement := edge(1)
	replacement.Origin = OriginASTResolved
	g.AddEdge(replacement)
	if edges := g.GetInEdges(target); len(edges) != 4 || edges[1].Origin != OriginASTResolved {
		t.Fatalf("replacement did not stay in its slot: %v", edges)
	}
	if !g.RemoveEdge(edge(0).From, target, EdgeCalls) || g.RemoveEdge(edge(0).From, target, EdgeCalls) {
		t.Fatal("small bucket removal must remove exactly one edge")
	}
	g.AddEdge(edge(4))
	g.AddEdge(edge(5))
	if positions := shard.inEdgeIdx[target]; len(positions) != 5 {
		t.Fatalf("expected position map for all five incoming edges, got %v", positions)
	}
	for i := 1; i <= 5; i++ {
		if !g.RemoveEdge(edge(i).From, target, EdgeCalls) {
			t.Fatalf("promoted bucket lost edge %d", i)
		}
	}
	if len(g.GetInEdges(target)) != 0 || shard.inEdgeIdx[target] != nil {
		t.Fatal("empty bucket retained edges or its index")
	}
}

func BenchmarkGraphIncomingEdgeBuckets(b *testing.B) {
	for _, fanIn := range []int{2, 8192} {
		b.Run("fan-in-"+strconv.Itoa(fanIn), func(b *testing.B) {
			edges := make([]Edge, 8192)
			for i := range edges {
				edges[i] = Edge{
					From: "repo/main.go::caller" + strconv.Itoa(i),
					To:   "repo/main.go::callee" + strconv.Itoa(i/fanIn),
					Kind: EdgeCalls,
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				g := New()
				for i := range edges {
					g.AddEdge(&edges[i])
				}
				if g.EdgeCount() != len(edges) {
					b.Fatal("edge count mismatch")
				}
			}
		})
	}
}
