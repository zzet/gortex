package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// suppressSubGraph builds a SubGraph whose node set is exactly the union of
// the edges' endpoints — the shape find_usages / get_callers hand to the
// adaptive selection partition.
func suppressSubGraph(edges ...*graph.Edge) *SubGraph {
	sg := &SubGraph{Edges: edges}
	seen := map[string]bool{}
	for _, e := range edges {
		for _, id := range []string{e.From, e.To} {
			if !seen[id] {
				seen[id] = true
				sg.Nodes = append(sg.Nodes, &graph.Node{ID: id})
			}
		}
	}
	return sg
}

func suppressNodeIDs(sg *SubGraph) []string {
	ids := make([]string, 0, len(sg.Nodes))
	for _, n := range sg.Nodes {
		ids = append(ids, n.ID)
	}
	return ids
}

func TestSuppressRedundantTextMatches_KeepsConfirmedAndInferred(t *testing.T) {
	sg := suppressSubGraph(
		&graph.Edge{From: "a.go::caller", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		&graph.Edge{From: "e.go::heuristic", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		&graph.Edge{From: "c.go::other", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
		&graph.Edge{From: "d.go::noise", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	)
	sg.SuppressRedundantTextMatches()

	require.Len(t, sg.Edges, 2)
	assert.Equal(t, "a.go::caller", sg.Edges[0].From)
	assert.Equal(t, "e.go::heuristic", sg.Edges[1].From)
	assert.Equal(t, 2, sg.HeuristicSuppressed, "only both known text rows are hidden")
	assert.Equal(t, 2, sg.TextMatchedSuppressed, "known name-match subset")
}

func TestSuppressRedundantTextMatches_KeepsTextWhenOnlyEvidence(t *testing.T) {
	sg := suppressSubGraph(
		&graph.Edge{From: "c.go::other", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
		&graph.Edge{From: "d.go::more", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	)
	sg.SuppressRedundantTextMatches()

	assert.Len(t, sg.Edges, 2)
	assert.Zero(t, sg.HeuristicSuppressed)
	assert.Zero(t, sg.TextMatchedSuppressed)
}

func TestSuppressRedundantTextMatches_KeepsInferredWhenNoConfirmed(t *testing.T) {
	sg := suppressSubGraph(
		&graph.Edge{From: "a.go::inferred", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		&graph.Edge{From: "c.go::text", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	)
	sg.SuppressRedundantTextMatches()

	require.Len(t, sg.Edges, 1)
	assert.Equal(t, "a.go::inferred", sg.Edges[0].From)
	assert.Equal(t, 1, sg.HeuristicSuppressed)
	assert.Equal(t, 1, sg.TextMatchedSuppressed)
}

func TestSuppressRedundantTextMatches_KeepsHighConfidenceBackfill(t *testing.T) {
	untagged := &graph.Edge{From: "u.go::legacy", To: "b.go::T.Get", Kind: graph.EdgeCalls, Confidence: 1.0}
	require.NotEqual(t, graph.OriginTextMatched, untagged.EffectiveOrigin(),
		"precondition: a confidence-1.0 call edge backfills to ast_resolved")

	sg := suppressSubGraph(
		&graph.Edge{From: "a.go::caller", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		untagged,
		&graph.Edge{From: "c.go::noise", To: "b.go::T.Get", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	)
	sg.SuppressRedundantTextMatches()

	require.Len(t, sg.Edges, 2)
	assert.Equal(t, 1, sg.HeuristicSuppressed)
	assert.Equal(t, 1, sg.TextMatchedSuppressed)
	assert.ElementsMatch(t,
		[]string{"a.go::caller", "u.go::legacy", "c.go::noise", "b.go::T.Get"},
		suppressNodeIDs(sg))
}

func TestSuppressRedundantTextMatches_NilAndEmptySafe(t *testing.T) {
	var nilSG *SubGraph
	assert.NotPanics(t, func() { nilSG.SuppressRedundantTextMatches() })

	empty := &SubGraph{}
	empty.SuppressRedundantTextMatches()
	assert.Zero(t, empty.HeuristicSuppressed)
	assert.Zero(t, empty.TextMatchedSuppressed)
}
