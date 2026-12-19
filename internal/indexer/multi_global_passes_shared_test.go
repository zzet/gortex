package indexer

import "github.com/zzet/gortex/internal/graph"

func countEdges(g graph.Store, kind graph.EdgeKind) int {
	n := 0
	for _, e := range g.AllEdges() {
		if e.Kind == kind {
			n++
		}
	}
	return n
}
