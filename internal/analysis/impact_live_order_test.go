package analysis

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// A composed reader can return the same visible edges in different physical
// orders. It has only the legacy prefix read, which returns whole buckets.
type impactUnorderedReader struct {
	graph.Reader
	incoming map[string][]*graph.Edge
}

func (r impactUnorderedReader) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, _ int) (map[string][]*graph.Edge, bool, error) {
	out := make(map[string][]*graph.Edge, len(ids))
	for _, id := range ids {
		out[id] = r.incoming[id]
	}
	return out, false, ctx.Err()
}

// Once the candidate budget cuts a tier, two equivalent views must admit the
// same callers, whatever order each stores them in.
func TestLiveImpactCapIsReaderIndependent(t *testing.T) {
	measure := func(g *graph.Graph, incoming map[string][]*graph.Edge) *ImpactResult {
		r := &ImpactResult{ByDepth: make(map[int][]ImpactEntry)}
		fillImpactLive(context.Background(), impactUnorderedReader{g, incoming}, r, []string{"seed"})
		return r
	}
	build := func(edges [][2]string) (*graph.Graph, map[string][]*graph.Edge, map[string][]*graph.Edge) {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "seed", Name: "seed", Kind: graph.KindFunction})
		ordered := make(map[string][]*graph.Edge)
		for _, e := range edges {
			g.AddNode(&graph.Node{ID: e[0], Name: e[0], Kind: graph.KindFunction})
			ordered[e[1]] = append(ordered[e[1]], &graph.Edge{From: e[0], To: e[1], Kind: graph.EdgeCalls, Confidence: 1})
		}
		reversed := make(map[string][]*graph.Edge)
		for id, bucket := range ordered {
			reversed[id] = slices.Clone(bucket)
			slices.Reverse(reversed[id])
		}
		return g, ordered, reversed
	}

	t.Run("edge budget cuts a frontier", func(t *testing.T) {
		var edges [][2]string
		for _, parent := range []string{"a", "z"} {
			edges = append(edges, [2]string{parent, "seed"})
			for i := range 40 {
				edges = append(edges, [2]string{fmt.Sprintf("%s-%02d", parent, i), parent})
			}
		}
		g, ordered, reversed := build(edges)
		want, got := measure(g, ordered), measure(g, reversed)
		require.True(t, got.Truncated)
		require.Len(t, got.ByDepth[1], 2)
		require.Len(t, got.ByDepth[2], maxImpactEntriesPerTier-1)
		require.ElementsMatch(t, want.ByDepth[1], got.ByDepth[1], "the complete tier retains encounter order")
		require.ElementsMatch(t, want.ByDepth[2], got.ByDepth[2], "the cut tier admits the same callers")
		require.Equal(t, "z", reversed["seed"][0].From, "must not reorder reader-owned edges")
	})

	// A tier with exactly the edge budget is not cut by edges, but it holds
	// one entry more than the per-tier cap.
	t.Run("tier fills the edge budget exactly", func(t *testing.T) {
		var edges [][2]string
		for i := range maxImpactEntriesPerTier + 1 {
			edges = append(edges, [2]string{fmt.Sprintf("c-%02d", i), "seed"})
		}
		g, ordered, reversed := build(edges)
		want, got := measure(g, ordered), measure(g, reversed)
		require.True(t, got.Truncated)
		require.Len(t, got.ByDepth[1], maxImpactEntriesPerTier)
		require.Equal(t, want.ByDepth[1], got.ByDepth[1])
	})
}
