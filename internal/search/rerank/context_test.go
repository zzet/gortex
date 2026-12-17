package rerank

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestCandidateStructuralClusterCountsStructuralEdgesOnly(t *testing.T) {
	var nilCtx *Context
	require.Nil(t, nilCtx.CandidateStructuralClusterCounts(map[string]struct{}{"a": {}, "b": {}}))

	emptyCtx := &Context{}
	require.Nil(t, emptyCtx.CandidateStructuralClusterCounts(map[string]struct{}{"a": {}, "b": {}}))

	ctx := &Context{}
	ctx.SeedEdgeCaches(
		map[string][]*graph.Edge{
			"d": {
				{From: "c", To: "d", Kind: graph.EdgeImplements},
				{From: "e", To: "d", Kind: graph.EdgeTests},
			},
		},
		map[string][]*graph.Edge{
			"a": {
				{From: "a", To: "b", Kind: graph.EdgeCalls},
				{From: "a", To: "b", Kind: graph.EdgeReferences}, // duplicate peer counts once
				{From: "a", To: "c", Kind: graph.EdgeReads},
				{From: "a", To: "a", Kind: graph.EdgeWrites},       // self-loop ignored
				{From: "a", To: "outsider", Kind: graph.EdgeCalls}, // non-eligible ignored
				{From: "a", To: "e", Kind: graph.EdgeSimilarTo},    // non-structural ignored
				{From: "a", To: "f", Kind: graph.EdgeCoChange},     // non-structural ignored
			},
			"b": {
				{From: "b", To: "e", Kind: graph.EdgeReturns},
				{From: "b", To: "f", Kind: graph.EdgeTypedAs},
			},
		},
		true,
	)

	require.Nil(t, ctx.CandidateStructuralClusterCounts(nil))
	require.Nil(t, ctx.CandidateStructuralClusterCounts(map[string]struct{}{"a": {}}))

	eligible := map[string]struct{}{
		"a": {}, "b": {}, "c": {}, "d": {}, "e": {}, "f": {}, "isolated": {},
	}
	got := ctx.CandidateStructuralClusterCounts(eligible)
	require.Equal(t, map[string]int{
		"a": 2, // b, c
		"b": 3, // a (via one-sided a->b), e, f
		"c": 2, // a (one-sided out), d (one-sided in)
		"d": 1, // c (EdgeTests from e ignored)
		"e": 1, // b (EdgeSimilarTo from a and EdgeTests to d ignored)
		"f": 1, // b (EdgeCoChange from a ignored)
	}, got)
	require.Zero(t, got["isolated"])
}
