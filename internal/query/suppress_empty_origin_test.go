package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// An unstamped zero-confidence call is name-only evidence (EffectiveOrigin
// backfills to text_matched), not an implicit resolver-verified binding. A
// confirmed caller therefore hides it and counts it in BOTH the total hidden
// counter and the text-only subset.
func TestAdaptiveSelection_UnstampedZeroConfidenceIsTextEvidence(t *testing.T) {
	unstamped := &graph.Edge{From: "c.go::legacy", To: "b.go::Target", Kind: graph.EdgeCalls}
	require.Equal(t, graph.OriginTextMatched, unstamped.EffectiveOrigin(),
		"precondition: a zero-confidence call edge displays as text_matched")

	sg := suppressSubGraph(
		&graph.Edge{From: "a.go::strong", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		unstamped,
		&graph.Edge{From: "d.go::noise", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	)
	sg.SuppressRedundantTextMatches()

	require.Len(t, sg.Edges, 1)
	require.Equal(t, "a.go::strong", sg.Edges[0].From)
	assert.Equal(t, 2, sg.HeuristicSuppressed)
	assert.Equal(t, 2, sg.TextMatchedSuppressed)
}

// Inferred-only evidence keeps the inferred rows and withholds the weaker
// name-only rows; the hidden count is total, while text_matched_suppressed is
// its normalized text-only subset.
func TestAdaptiveSelection_InferredOnlyHidesText(t *testing.T) {
	sg := suppressSubGraph(
		&graph.Edge{From: "a.go::inferred", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		&graph.Edge{From: "b.go::text1", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
		&graph.Edge{From: "c.go::text2", To: "b.go::Target", Kind: graph.EdgeCalls},
	)
	sg.SuppressRedundantTextMatches()

	require.Len(t, sg.Edges, 1)
	assert.Equal(t, "a.go::inferred", sg.Edges[0].From)
	assert.Equal(t, 2, sg.HeuristicSuppressed)
	assert.Equal(t, 2, sg.TextMatchedSuppressed)
}

// The mixed five-row contract from the plan: one LSP caller, one inferred
// call, one explicit text match, one unstamped zero-confidence call and one
// distinct placeholder (placeholder counting lives in the candidate path).
// Default selection keeps the LSP row and withholds the three bound rows.
func TestAdaptiveSelection_PlanExample(t *testing.T) {
	newEdges := func() []*graph.Edge {
		return []*graph.Edge{
			{From: "lsp.go::Strong", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
			{From: "inf.go::Inferred", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
			{From: "txt.go::Text", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
			{From: "raw.go::Unstamped", To: "b.go::Target", Kind: graph.EdgeCalls},
		}
	}
	sg := suppressSubGraph(newEdges()...)
	sg.SuppressRedundantTextMatches()

	require.Len(t, sg.Edges, 1)
	assert.Equal(t, "lsp.go::Strong", sg.Edges[0].From)
	assert.Equal(t, 3, sg.HeuristicSuppressed)
	assert.Equal(t, 2, sg.TextMatchedSuppressed)

	// Explicit text expansion bypasses adaptive selection and restores all
	// bound rows; it does not count them as suppressed.
	expanded := suppressSubGraph(newEdges()...)
	expanded.ApplyUsageSelection(graph.OriginTextMatched)
	assert.Len(t, expanded.Edges, 4)
	assert.Zero(t, expanded.HeuristicSuppressed, "explicit filtering does not count adaptive suppression")
	assert.Zero(t, expanded.TextMatchedSuppressed)
}

// EffectiveOrigin backfills semantic_source to LSP and structural kinds to
// ast_resolved. Both are confirmed and must hide text evidence.
func TestAdaptiveSelection_BackfilledConfirmedEvidence(t *testing.T) {
	t.Run("semantic_source", func(t *testing.T) {
		semantic := &graph.Edge{
			From: "a.go::typed", To: "b.go::Target", Kind: graph.EdgeCalls,
			Meta: map[string]any{"semantic_source": "gopls"},
		}
		require.Equal(t, graph.OriginLSPResolved, semantic.EffectiveOrigin())
		sg := suppressSubGraph(semantic, &graph.Edge{From: "c.go::text", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched})
		sg.SuppressRedundantTextMatches()
		require.Len(t, sg.Edges, 1)
		assert.Equal(t, 1, sg.HeuristicSuppressed)
		assert.Equal(t, 1, sg.TextMatchedSuppressed)
	})
	t.Run("structural", func(t *testing.T) {
		structural := &graph.Edge{From: "a.go::use", To: "b.go::Target", Kind: graph.EdgeImports}
		require.Equal(t, graph.OriginASTResolved, structural.EffectiveOrigin())
		sg := suppressSubGraph(structural, &graph.Edge{From: "c.go::text", To: "b.go::Target", Kind: graph.EdgeCalls})
		sg.SuppressRedundantTextMatches()
		require.Len(t, sg.Edges, 1)
		assert.Equal(t, 1, sg.HeuristicSuppressed)
		assert.Equal(t, 1, sg.TextMatchedSuppressed)
	})
}

// Explicit floors bypass adaptive selection. Unknown origins rank zero, fail
// every known explicit floor, and never confirm anything.
func TestAdaptiveSelection_ExplicitFloorsAndUnknownOrigins(t *testing.T) {
	unknown := &graph.Edge{From: "u.go::mystery", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: "mystery_origin"}
	edges := []*graph.Edge{
		{From: "lsp.go::Strong", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "inf.go::Inferred", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		{From: "txt.go::Text", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
		unknown,
	}
	for _, tc := range []struct {
		floor     string
		wantNames []string
	}{
		{graph.OriginASTResolved, []string{"lsp.go::Strong"}},
		{graph.OriginASTInferred, []string{"lsp.go::Strong", "inf.go::Inferred"}},
		{graph.OriginTextMatched, []string{"lsp.go::Strong", "inf.go::Inferred", "txt.go::Text"}},
	} {
		t.Run(tc.floor, func(t *testing.T) {
			sg := suppressSubGraph(edges...)
			sg.ApplyUsageSelection(tc.floor)
			var got []string
			for _, e := range sg.Edges {
				got = append(got, e.From)
			}
			assert.Equal(t, tc.wantNames, got)
			assert.Zero(t, sg.HeuristicSuppressed, "explicit floor is not adaptive suppression")
		})
	}
	onlyUnknown := suppressSubGraph(unknown)
	onlyUnknown.ApplyUsageSelection(graph.OriginTextMatched)
	assert.Empty(t, onlyUnknown.Edges)
	require.NotNil(t, onlyUnknown.TierFiltered)
	assert.Equal(t, 1, onlyUnknown.TierFiltered.EdgesBelowMinTier)
	assert.Equal(t, "mystery_origin", onlyUnknown.TierFiltered.MaxAvailableTier)
}

// Speculation is independent of adaptive selection: speculative rows never
// trigger suppression or inflate counts, are excluded by default, and stay
// outside the adaptive decision when explicitly included.
func TestAdaptiveSelection_SpeculationIsIndependent(t *testing.T) {
	mkSpec := func() *graph.Edge {
		return &graph.Edge{
			From: "spec.go::Dynamic", To: "b.go::Target", Kind: graph.EdgeCalls,
			Origin: graph.OriginSpeculative,
			Meta:   map[string]any{graph.MetaSpeculative: true},
		}
	}
	// Speculative-only does not create a floor.
	sg := suppressSubGraph(mkSpec())
	sg.SuppressRedundantTextMatches()
	assert.Len(t, sg.Edges, 1)
	assert.Zero(t, sg.HeuristicSuppressed)

	// With a confirmed row, text is hidden but speculative is retained and
	// not counted.
	sg = suppressSubGraph(
		mkSpec(),
		&graph.Edge{From: "lsp.go::Strong", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		&graph.Edge{From: "txt.go::Text", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	)
	sg.SuppressRedundantTextMatches()
	require.Len(t, sg.Edges, 2)
	assert.Equal(t, 1, sg.HeuristicSuppressed)
	assert.Equal(t, 1, sg.TextMatchedSuppressed)
	seenSpec := false
	for _, e := range sg.Edges {
		if e.From == "spec.go::Dynamic" {
			seenSpec = true
		}
	}
	assert.True(t, seenSpec, "opted-in speculative evidence stays outside the adaptive decision")

	// Excluded by default.
	sg = suppressSubGraph(
		mkSpec(),
		&graph.Edge{From: "lsp.go::Strong", To: "b.go::Target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
	)
	sg.FilterSpeculative(false)
	require.Len(t, sg.Edges, 1)
	assert.Equal(t, "lsp.go::Strong", sg.Edges[0].From)

	// An explicit floor still applies when speculative edges were opted in:
	// even a speculative edge carrying a stronger raw origin ranks below
	// text_matched and is dropped by explicit text_matched filtering.
	sg = suppressSubGraph(
		&graph.Edge{
			From: "spec.go::StrongMeta", To: "b.go::Target", Kind: graph.EdgeCalls,
			Origin: graph.OriginASTResolved,
			Meta:   map[string]any{graph.MetaSpeculative: true},
		},
	)
	sg.FilterSpeculative(true)
	sg.ApplyUsageSelection(graph.OriginTextMatched)
	assert.Empty(t, sg.Edges)
	require.NotNil(t, sg.TierFiltered)
	assert.Equal(t, 1, sg.TierFiltered.EdgesBelowMinTier)
	assert.Equal(t, graph.OriginSpeculative, sg.TierFiltered.MaxAvailableTier)
}

func TestAdaptiveSelection_NilAndEmptySafe(t *testing.T) {
	var nilSG *SubGraph
	assert.NotPanics(t, func() { nilSG.SuppressRedundantTextMatches() })
	assert.NotPanics(t, func() { nilSG.ApplyUsageSelection(graph.OriginTextMatched) })

	empty := &SubGraph{}
	empty.SuppressRedundantTextMatches()
	assert.Zero(t, empty.HeuristicSuppressed)
	assert.Zero(t, empty.TextMatchedSuppressed)
}
