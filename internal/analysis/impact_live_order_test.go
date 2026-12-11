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
// orders and does not necessarily expose a bounded incoming-edge read.
type impactUnorderedReader struct {
	graph.Reader
	incoming map[string][]*graph.Edge
}

func (r impactUnorderedReader) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	out := make(map[string][]*graph.Edge, len(ids))
	for _, id := range ids {
		out[id] = r.incoming[id]
	}
	return out
}

func TestLiveImpactCutsAnOrderedVisibleFrontier(t *testing.T) {
	g := graph.New()
	ordered := make(map[string][]*graph.Edge)
	add := func(from, to string) {
		g.AddNode(&graph.Node{ID: from, Name: from, Kind: graph.KindFunction})
		ordered[to] = append(ordered[to], &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, Confidence: 1})
	}
	for _, parent := range []string{"a", "z"} {
		add(parent, "seed")
		for i := range 40 {
			add(fmt.Sprintf("%s-%02d", parent, i), parent)
		}
	}
	shuffled := make(map[string][]*graph.Edge)
	for id, edges := range ordered {
		shuffled[id] = slices.Clone(edges)
		slices.Reverse(shuffled[id])
	}

	measure := func(incoming map[string][]*graph.Edge) *ImpactResult {
		r := &ImpactResult{ByDepth: make(map[int][]ImpactEntry)}
		fillImpactLive(context.Background(), impactUnorderedReader{g, incoming}, r, []string{"seed"})
		return r
	}
	want, got := measure(ordered), measure(shuffled)
	require.True(t, got.Truncated)
	require.Len(t, got.ByDepth[1], 2)
	require.Len(t, got.ByDepth[2], maxImpactEntriesPerTier-1)
	require.ElementsMatch(t, want.ByDepth[1], got.ByDepth[1], "the complete tier retains encounter order")
	require.Equal(t, want.ByDepth[2], got.ByDepth[2], "the capped tier has a stable prefix and order")
	require.Equal(t, "z", shuffled["seed"][0].From, "must not reorder reader-owned edges")
}
