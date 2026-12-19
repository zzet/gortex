package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// fnNodeID returns the function/method node ID named `name` defined in
// graph file `file`, failing the test if it is absent.
func fnNodeID(t *testing.T, g graph.Store, file, name string) string {
	t.Helper()
	for _, n := range g.GetFileNodes(file) {
		if n.Name == name && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
			return n.ID
		}
	}
	t.Fatalf("function %q in %s not found", name, file)
	return ""
}

// callTargetFrom returns the To of the (single) EdgeCalls edge leaving
// node `fromID`.
func callTargetFrom(t *testing.T, g graph.Store, fromID string) string {
	t.Helper()
	return callEdgeFrom(t, g, fromID).To
}

// callEdgeFrom returns the (single) EdgeCalls edge pointer leaving node
// `fromID`, failing the test if there is none.
func callEdgeFrom(t *testing.T, g graph.Store, fromID string) *graph.Edge {
	t.Helper()
	for _, e := range g.GetOutEdges(fromID) {
		if e.Kind == graph.EdgeCalls {
			return e
		}
	}
	t.Fatalf("no call edge from %s", fromID)
	return nil
}
