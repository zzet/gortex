package analysis

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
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

// Reproduces zzet/gortex#2580: capped live impact still depends on reader
// storage order at the exact candidate budget on bounded readers and when
// frontier discovery order picks a source's representative edge.
func TestLiveImpactStorageOrderIndependence(t *testing.T) {
	measure := func(r graph.Reader) *ImpactResult {
		res := &ImpactResult{ByDepth: make(map[int][]ImpactEntry)}
		fillImpactLive(context.Background(), r, res, []string{"seed"})
		return res
	}

	buildNodesAndEdges := func(edges []*graph.Edge) ([]*graph.Node, []*graph.Edge, []*graph.Edge) {
		seen := map[string]bool{"seed": true}
		nodes := []*graph.Node{{ID: "seed", Name: "seed", Kind: graph.KindFunction}}
		for _, e := range edges {
			for _, id := range [...]string{e.From, e.To} {
				if !seen[id] {
					seen[id] = true
					nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
				}
			}
		}
		reversed := slices.Clone(edges)
		slices.Reverse(reversed)
		return nodes, edges, reversed
	}

	exactBudgetEdges := func() []*graph.Edge {
		edges := make([]*graph.Edge, 0, maxImpactEntriesPerTier+1)
		for i := range maxImpactEntriesPerTier + 1 {
			edges = append(edges, &graph.Edge{
				From:       fmt.Sprintf("c-%02d", i),
				To:         "seed",
				Kind:       graph.EdgeCalls,
				Confidence: 1,
			})
		}
		return edges
	}

	t.Run("exact budget on bounded in-memory graph", func(t *testing.T) {
		nodes, forwardEdges, reversedEdges := buildNodesAndEdges(exactBudgetEdges())
		gForward, gReversed := graph.New(), graph.New()
		gForward.AddBatch(nodes, forwardEdges)
		gReversed.AddBatch(nodes, reversedEdges)

		want, got := measure(gForward), measure(gReversed)
		require.True(t, want.Truncated)
		require.True(t, got.Truncated)
		require.Len(t, want.ByDepth[1], maxImpactEntriesPerTier)
		require.Len(t, got.ByDepth[1], maxImpactEntriesPerTier)
		require.Equal(t, want.ByDepth, got.ByDepth)
	})

	t.Run("exact budget on bounded sqlite store", func(t *testing.T) {
		nodes, forwardEdges, reversedEdges := buildNodesAndEdges(exactBudgetEdges())
		sForward, err := store_sqlite.Open(filepath.Join(t.TempDir(), "forward.db"))
		require.NoError(t, err)
		defer sForward.Close()
		sReversed, err := store_sqlite.Open(filepath.Join(t.TempDir(), "reversed.db"))
		require.NoError(t, err)
		defer sReversed.Close()

		sForward.AddBatch(nodes, forwardEdges)
		sReversed.AddBatch(nodes, reversedEdges)

		want, got := measure(sForward), measure(sReversed)
		require.True(t, want.Truncated)
		require.True(t, got.Truncated)
		require.Len(t, want.ByDepth[1], maxImpactEntriesPerTier)
		require.Len(t, got.ByDepth[1], maxImpactEntriesPerTier)
		require.Equal(t, want.ByDepth, got.ByDepth)
	})

	t.Run("frontier order determines representative edge for multi-target source", func(t *testing.T) {
		edges := []*graph.Edge{
			{From: "a", To: "seed", Kind: graph.EdgeCalls, Confidence: 1.0},
			{From: "z", To: "seed", Kind: graph.EdgeCalls, Confidence: 1.0},
			{From: "shared", To: "a", Kind: graph.EdgeCalls, Confidence: 0.5},
			{From: "shared", To: "z", Kind: graph.EdgeCalls, Confidence: 1.0},
		}
		nodes, forwardEdges, reversedEdges := buildNodesAndEdges(edges)

		t.Run("bounded in-memory graph", func(t *testing.T) {
			gForward, gReversed := graph.New(), graph.New()
			gForward.AddBatch(nodes, forwardEdges)
			gReversed.AddBatch(nodes, reversedEdges)

			want, got := measure(gForward), measure(gReversed)
			require.ElementsMatch(t, want.ByDepth[1], got.ByDepth[1])
			require.Equal(t, want.ByDepth[2], got.ByDepth[2])
		})

		t.Run("legacy unordered reader", func(t *testing.T) {
			g := graph.New()
			g.AddBatch(nodes, forwardEdges)
			ordered := make(map[string][]*graph.Edge)
			for _, e := range forwardEdges {
				ordered[e.To] = append(ordered[e.To], e)
			}
			reversed := make(map[string][]*graph.Edge, len(ordered))
			for id, bucket := range ordered {
				reversed[id] = slices.Clone(bucket)
				slices.Reverse(reversed[id])
			}

			want := measure(impactUnorderedReader{g, ordered})
			got := measure(impactUnorderedReader{g, reversed})
			require.ElementsMatch(t, want.ByDepth[1], got.ByDepth[1])
			require.Equal(t, want.ByDepth[2], got.ByDepth[2])
		})
	})

	t.Run("capped hydration preserves caller tier slice", func(t *testing.T) {
		g := graph.New()
		tier := make([]reach.Entry, 0, maxImpactEntriesPerTier+1)
		for i := maxImpactEntriesPerTier; i >= 0; i-- {
			id := fmt.Sprintf("c-%02d", i)
			g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
			tier = append(tier, reach.Entry{ID: id, Conf: 1, Label: "EXTRACTED"})
		}
		original := slices.Clone(tier)
		res := &ImpactResult{ByDepth: make(map[int][]ImpactEntry)}
		hydrateImpactTiers(context.Background(), g, res, [3][]reach.Entry{tier}, reach.Status{})

		require.True(t, res.Truncated)
		require.Len(t, res.ByDepth[1], maxImpactEntriesPerTier)
		require.Equal(t, "c-00", res.ByDepth[1][0].ID)
		require.Equal(t, "c-49", res.ByDepth[1][maxImpactEntriesPerTier-1].ID)
		require.Equal(t, original, tier, "must not mutate caller-owned tier slice")
	})
}

func TestLiveImpactSQLiteAnswerIgnoresRowOrder(t *testing.T) {
	measure := func(t *testing.T, nodes []*graph.Node, edges []*graph.Edge) *ImpactResult {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "rows.db"))
		require.NoError(t, err)
		defer s.Close()
		s.AddBatch(nodes, edges)
		res := &ImpactResult{ByDepth: make(map[int][]ImpactEntry)}
		fillImpactLive(context.Background(), s, res, []string{"seed"})
		return res
	}

	for _, tc := range []struct {
		name      string
		callers   int
		listed    int
		truncated bool
	}{
		{name: "below the limit", callers: 5, listed: 6},
		{name: "above the limit", callers: maxImpactEntriesPerTier + 30, listed: maxImpactEntriesPerTier - 1, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []*graph.Node{
				{ID: "seed", Name: "seed", Kind: graph.KindFunction},
				{ID: "a-reference", Name: "a-reference", Kind: graph.KindFunction},
			}
			edges := []*graph.Edge{{From: "a-reference", To: "seed", Kind: graph.EdgeReferences, Line: 1, Confidence: 1}}
			for i := range tc.callers {
				id := fmt.Sprintf("c-%02d", i)
				nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
				edges = append(edges,
					&graph.Edge{From: id, To: "seed", Kind: graph.EdgeCalls, Line: 1, Confidence: 0.5},
					&graph.Edge{From: id, To: "seed", Kind: graph.EdgeReferences, Line: 2, Confidence: 1},
				)
			}
			edges = append(edges,
				&graph.Edge{From: "c-00", To: "seed", Kind: graph.EdgeCalls, Line: 9, Confidence: 1},
				&graph.Edge{From: "c-00", To: "seed", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3, Confidence: 0.9},
			)
			reversed := slices.Clone(edges)
			slices.Reverse(reversed)

			want, got := measure(t, nodes, edges), measure(t, nodes, reversed)
			require.Equal(t, tc.truncated, got.Truncated)
			require.Len(t, got.ByDepth[1], tc.listed)
			require.Equal(t, want.ByDepth, got.ByDepth)
			require.True(t, slices.IsSortedFunc(got.ByDepth[1], func(a, b ImpactEntry) int {
				return cmp.Compare(a.ID, b.ID)
			}))
		})
	}
}
