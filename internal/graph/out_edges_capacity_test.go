package graph

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAddBatchReservesOnlyDistinctOutgoingRun(t *testing.T) {
	const n = 37
	g := New()
	edges := make([]*Edge, n)
	for i := range edges {
		edges[i] = &Edge{From: "caller", To: "target", Kind: EdgeCalls, FilePath: "a.go", Line: i + 1}
	}
	g.AddBatch(nil, edges)
	s := g.shardFor("caller")
	require.Equal(t, n, cap(s.outEdges["caller"]))
	require.Equal(t, n, cap(s.outEdgeKeys["caller"]))
	require.Equal(t, edges, g.GetOutEdges("caller"))

	replacement := *edges[3]
	replacement.Origin = "replacement"
	g.AddBatch(nil, []*Edge{&replacement})
	require.Same(t, &replacement, g.FindEdgesByIdentities([]EdgeIdentity{EdgeIdentityFor(&replacement)})[EdgeIdentityFor(&replacement)])
	require.True(t, g.RemoveEdge(replacement.From, replacement.To, replacement.Kind))
	require.Less(t, len(g.GetOutEdges("caller")), n)

	duplicate := &Edge{From: "other", To: "target", Kind: EdgeCalls, Line: 5}
	for i := range edges {
		edges[i] = duplicate
	}
	g.AddBatch(nil, edges)
	s = g.shardFor("other")
	require.Len(t, s.outEdges["other"], 1)
	require.Less(t, cap(s.outEdges["other"]), n)
}

func BenchmarkAddBatchOutgoingRuns(b *testing.B) {
	for _, n := range []int{1, 16, 64, 256} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			edges := make([]*Edge, 256)
			for i := range edges {
				edges[i] = &Edge{From: "caller-" + strconv.Itoa(i/n), To: "target", Kind: EdgeCalls, Line: i + 1}
			}
			b.ReportAllocs()
			for b.Loop() {
				g := New()
				g.AddBatch(nil, edges)
			}
		})
	}
}
