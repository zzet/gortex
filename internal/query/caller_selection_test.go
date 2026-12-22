package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func callerFixture(edges []*graph.Edge, seedID string) *SubGraph {
	seen := map[string]bool{seedID: true}
	ids := []string{seedID}
	for _, e := range edges {
		for _, id := range []string{e.From, e.To} {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	sg := &SubGraph{Edges: edges}
	for _, id := range ids {
		sg.Nodes = append(sg.Nodes, &graph.Node{ID: id, FilePath: id + ".go", StartLine: 1})
	}
	return sg
}

func edgeFroms(edges []*graph.Edge) []string {
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		out = append(out, e.From)
	}
	return out
}

func callerNodeIDs(sg *SubGraph) []string {
	out := make([]string, 0, len(sg.Nodes))
	for _, n := range sg.Nodes {
		out = append(out, n.ID)
	}
	return out
}

// A strong edge two hops away must not suppress the only incoming evidence to
// a different callee: the floor is evaluated per destination, not globally.
func TestSelectCallerGraph_PerCalleeEvidenceKeepsIndependentPaths(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "C", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
		{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		{From: "D", To: "A", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "A", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
	}, "target")
	hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
	assert.Zero(t, hidden)
	assert.Zero(t, textHidden)
	require.Len(t, sg.Edges, 4, "evidence about Target/A must not suppress C->B")
	assert.ElementsMatch(t, []string{"A", "B", "C", "D", "target"}, callerNodeIDs(sg))
}

// Keeping the strong two-hop row beside a weak direct path: B->target is the
// only evidence for Target's direct caller group, so it survives.
func TestSelectCallerGraph_WeakDirectPathSurvivesStrongTwoHop(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	}, "target")
	hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
	assert.Zero(t, hidden)
	assert.Zero(t, textHidden)
	require.Len(t, sg.Edges, 2)
	assert.Equal(t, []string{"B", "A"}, edgeFroms(sg.Edges), "direct caller edge sorts before the two-hop edge")
}

// When a confirmed direct caller suppresses B->target, the disconnected
// two-hop row A->B is also omitted and counted: the total hidden count is the
// difference from the eligible reachable graph before suppression, while the
// known-name-match subset counts only the directly rejected row.
func TestSelectCallerGraph_ConfirmedDirectSuppressesTextAndCountsDisconnectedDescendants(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
		{From: "C", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
	}, "target")
	sg.CallerNotes = map[string]*graph.ConcurrencyAnnotation{
		"A": {SyncGuarded: true},
		"B": {SyncGuarded: true},
		"C": {SyncGuarded: true},
	}
	hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
	assert.Equal(t, 2, hidden, "B->target plus disconnected A->B")
	assert.Equal(t, 1, textHidden, "only B->target was a known name match")
	require.Len(t, sg.Edges, 1)
	assert.Equal(t, "C", sg.Edges[0].From)
	assert.Equal(t, []string{"target", "C"}, callerNodeIDs(sg))
	_, hasA := sg.CallerNotes["A"]
	_, hasB := sg.CallerNotes["B"]
	assert.False(t, hasA)
	assert.False(t, hasB)
	assert.Contains(t, sg.CallerNotes, "C")
}

// A caller reachable through another retained branch survives the suppression
// of its direct text edge; only the rejected edge is omitted and counted.
func TestSelectCallerGraph_AlternativePathSurvives(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
		{From: "B", To: "D", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		{From: "D", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "C", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
	}, "target")
	hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
	assert.Equal(t, 1, hidden, "only the suppressed direct text row is omitted")
	assert.Equal(t, 1, textHidden)
	assert.ElementsMatch(t, []string{"A", "B", "C", "D", "target"}, callerNodeIDs(sg))
	for _, e := range sg.Edges {
		if e.From == "B" && e.To == "target" {
			t.Fatalf("known text edge B->target should have been suppressed: %+v", e)
		}
	}
}

// Cycles among callers and through the seed terminate cleanly; when a seed
// group contains corroborated evidence, disconnected cycles are counted in
// the total hidden rows together with the rejected text edge.
func TestSelectCallerGraph_CyclesAndDisconnectedDescendants(t *testing.T) {
	t.Run("cycle survives beside confirmed evidence", func(t *testing.T) {
		sg := callerFixture([]*graph.Edge{
			{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
			{From: "B", To: "A", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
			{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
			{From: "C", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		}, "target")
		hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
		assert.Zero(t, hidden)
		assert.Zero(t, textHidden)
		require.Len(t, sg.Edges, 4)
		assert.ElementsMatch(t, []string{"A", "B", "C", "target"}, callerNodeIDs(sg))
	})
	t.Run("suppressed text disconnects caller cycle and counts rows", func(t *testing.T) {
		sg := callerFixture([]*graph.Edge{
			{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
			{From: "B", To: "A", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
			{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
			{From: "C", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		}, "target")
		hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
		assert.Equal(t, 3, hidden, "B->target plus both cycle edges no longer reach the seed")
		assert.Equal(t, 1, textHidden)
		require.Len(t, sg.Edges, 1)
		assert.Equal(t, "C", sg.Edges[0].From)
		assert.Equal(t, []string{"target", "C"}, callerNodeIDs(sg))
	})
}

// Alternative retained paths prevent a disconnected-branch count even when
// several branches converge: every edge that still reaches the seed survives.
func TestSelectCallerGraph_MergingBranchesKeepAllReachableEdges(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "A", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "C", To: "A", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
		{From: "C", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
	}, "target")
	hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
	assert.Zero(t, hidden)
	assert.Zero(t, textHidden)
	require.Len(t, sg.Edges, 4)
	assert.ElementsMatch(t, []string{"A", "B", "C", "target"}, callerNodeIDs(sg))
}

// Explicit filtering that leaves only a disconnected two-hop edge must still
// report tier_filtered, never classify the empty answer as unused.
func TestSelectCallerGraph_ExplicitFilterRecordsTierFilteredAfterReachability(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	}, "target")
	SelectCallerGraph(sg, "target", graph.OriginASTResolved, false)
	assert.Empty(t, sg.Edges)
	require.NotNil(t, sg.TierFiltered)
	assert.Equal(t, 1, sg.TierFiltered.EdgesBelowMinTier)
	assert.Equal(t, graph.OriginTextMatched, sg.TierFiltered.MaxAvailableTier)
}

// Direct callers come before deeper callers; within a hop, stronger evidence
// sorts first and indeterminate legacy bindings sort last.
func TestSelectCallerGraph_OrdersDirectFirstStrongestWithinHop(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "hop2", To: "directWeak", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "directWeak", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "directStrong", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "directLegacy", To: "target", Kind: graph.EdgeCalls},
	}, "target")
	SelectCallerGraph(sg, "target", "", false)
	require.Len(t, sg.Edges, 4)
	assert.Equal(t, []string{"directStrong", "directWeak", "directLegacy", "hop2"}, edgeFroms(sg.Edges))
	assert.Equal(t, []string{"target", "directStrong", "directWeak", "directLegacy", "hop2"}, callerNodeIDs(sg))
}

// Speculation is independent for callers too: a speculative direct edge
// neither triggers suppression nor counts as hidden when opted in, and is
// excluded by default.
func TestSelectCallerGraph_SpeculationIsIndependent(t *testing.T) {
	spec := &graph.Edge{
		From: "spec", To: "target", Kind: graph.EdgeCalls,
		Origin: graph.OriginSpeculative,
		Meta:   map[string]any{graph.MetaSpeculative: true},
	}
	sg := callerFixture([]*graph.Edge{
		spec,
		{From: "weak", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	}, "target")
	hidden, textHidden := SelectCallerGraph(sg, "target", "", true)
	assert.Zero(t, hidden)
	assert.Zero(t, textHidden)
	require.Len(t, sg.Edges, 2, "weak direct evidence survives because speculative evidence does not trigger suppression")

	sg = callerFixture([]*graph.Edge{
		{
			From: "spec", To: "target", Kind: graph.EdgeCalls,
			Origin: graph.OriginSpeculative,
			Meta:   map[string]any{graph.MetaSpeculative: true},
		},
		{From: "strong", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "weak", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	}, "target")
	hidden, textHidden = SelectCallerGraph(sg, "target", "", true)
	assert.Equal(t, 1, hidden)
	assert.Equal(t, 1, textHidden)
	assert.Contains(t, edgeFroms(sg.Edges), "spec", "opted-in speculative edges stay outside the adaptive decision")
	assert.NotContains(t, edgeFroms(sg.Edges), "weak")

	sg = callerFixture([]*graph.Edge{
		{
			From: "spec", To: "target", Kind: graph.EdgeCalls,
			Origin: graph.OriginSpeculative,
			Meta:   map[string]any{graph.MetaSpeculative: true},
		},
		{From: "strong", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
	}, "target")
	SelectCallerGraph(sg, "target", "", false)
	assert.NotContains(t, edgeFroms(sg.Edges), "spec")
}
