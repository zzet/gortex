package indexer

import "github.com/zzet/gortex/internal/graph"

func findKindNamed(g graph.Store, kind graph.NodeKind, name string) *graph.Node {
	for _, n := range g.FindNodesByName(name) {
		if n.Kind == kind {
			return n
		}
	}
	return nil
}
