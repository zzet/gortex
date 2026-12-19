package indexer

import "github.com/zzet/gortex/internal/graph"

// findEdge returns the first edge with the given kind, from, and to.
func findEdge(g graph.Store, kind graph.EdgeKind, from, to string) *graph.Edge {
	for _, e := range g.AllEdges() {
		if e != nil && e.Kind == kind && e.From == from && e.To == to {
			return e
		}
	}
	return nil
}
