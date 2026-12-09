package indexer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// park moves the edge from -> to onto placeholder and records it, as a restub
// does.
func park(t *testing.T, g *graph.Graph, e *graph.Edge, placeholder string) {
	t.Helper()
	old := e.To
	e.To = placeholder
	batch := []graph.EdgeReindex{{Edge: e, OldTo: old}}
	require.Empty(t, graph.ApplyEdgeReindexes(g, batch))
	recordParkedReferences(g, batch)
}

// Given a reference parked off Target, then it counts while it waits, also
// after its caller moved the call to another line, and it is forgotten once
// the edge is bound again. A pruning pass that checked an entry before it was
// recorded again leaves the new record in place.
func TestParkedReferencesFollowTheEdge(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.go::Target", Name: "Target", Kind: graph.KindFunction, FilePath: "a.go"})
	g.AddNode(&graph.Node{ID: "b.go::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "b.go"})
	e := &graph.Edge{From: "b.go::Caller", To: "a.go::Target", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 3}
	g.AddEdge(e)
	placeholder := graph.UnresolvedMarker + "Target"

	park(t, g, e, placeholder)
	require.Len(t, ParkedReferences(g, "a.go::Target"), 1)

	moved := g.GetOutEdges("b.go::Caller")[0]
	moved.Line = 9
	g.ReindexEdge(moved, placeholder)
	assert.Len(t, ParkedReferences(g, "a.go::Target"), 1, "a moved call still waits")

	ledger := ledgerFor(g, false)
	ledger.mu.Lock()
	snapshot := map[string][]parkedEntry{"a.go::Target": append([]parkedEntry(nil), ledger.byTarget["a.go::Target"]...)}
	ledger.compacting = true
	ledger.mu.Unlock()
	bound := g.GetOutEdges("b.go::Caller")[0]
	bound.To = "a.go::Target"
	g.ReindexEdge(bound, placeholder)
	park(t, g, g.GetOutEdges("b.go::Caller")[0], placeholder) // parked again while the pass ran
	bound = g.GetOutEdges("b.go::Caller")[0]
	bound.To = "a.go::Target"
	g.ReindexEdge(bound, placeholder)
	ledger.compact(g, snapshot) // sees the edge bound: the snapshot's entry is gone
	ledger.mu.Lock()
	assert.Len(t, ledger.byTarget["a.go::Target"], 1, "the record made during the pass survives it")
	ledger.mu.Unlock()

	assert.Empty(t, ParkedReferences(g, "a.go::Target"), "bound again")
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	assert.Empty(t, ledger.byTarget)
	assert.Zero(t, ledger.size)
}
