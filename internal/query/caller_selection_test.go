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

// A strong edge two hops away must not choose the floor for a weak direct
// caller edge: the floor comes from the seed's incoming edges only.
func TestSelectCallerGraph_DirectSeedFloorIgnoresStrongTwoHopEdge(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
		{From: "B", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched},
	}, "target")
	hidden, textHidden := SelectCallerGraph(sg, "target", "", false)
	assert.Zero(t, hidden)
	assert.Zero(t, textHidden)
	require.Len(t, sg.Edges, 2, "the only weak direct path must survive")
	assert.ElementsMatch(t, []string{"A", "B", "target"}, func() []string {
		var ids []string
		for _, n := range sg.Nodes {
			ids = append(ids, n.ID)
		}
		return ids
	}())
	assert.Equal(t, []string{"B", "A"}, edgeFroms(sg.Edges), "direct caller edge sorts before the two-hop edge")
}

// When a confirmed direct caller displaces the only weak direct path, the
// disconnected two-hop row and its caller note are pruned without being
// counted as evidence rejections.
func TestSelectCallerGraph_ConfirmedDirectCallerDisconnectsWeakPath(t *testing.T) {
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
	assert.Equal(t, 1, hidden, "only B->target is rejected on evidence")
	assert.Equal(t, 1, textHidden)
	require.Len(t, sg.Edges, 1)
	assert.Equal(t, "C", sg.Edges[0].From)
	var nodeIDs []string
	for _, n := range sg.Nodes {
		nodeIDs = append(nodeIDs, n.ID)
	}
	assert.Equal(t, []string{"target", "C"}, nodeIDs, "disconnected A/B nodes are pruned")
	_, hasA := sg.CallerNotes["A"]
	_, hasB := sg.CallerNotes["B"]
	assert.False(t, hasA)
	assert.False(t, hasB)
	assert.Contains(t, sg.CallerNotes, "C")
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
// sorts first.
func TestSelectCallerGraph_OrdersDirectFirstStrongestWithinHop(t *testing.T) {
	sg := callerFixture([]*graph.Edge{
		{From: "hop2", To: "directWeak", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "directWeak", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		{From: "directStrong", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved},
	}, "target")
	SelectCallerGraph(sg, "target", "", false)
	require.Len(t, sg.Edges, 3)
	assert.Equal(t, []string{"directStrong", "directWeak", "hop2"}, edgeFroms(sg.Edges))
	var nodeIDs []string
	for _, n := range sg.Nodes {
		nodeIDs = append(nodeIDs, n.ID)
	}
	assert.Equal(t, []string{"target", "directStrong", "directWeak", "hop2"}, nodeIDs)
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
