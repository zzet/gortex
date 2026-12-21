package mcp

import "github.com/zzet/gortex/internal/graph"

func addSynthEdge(g graph.Store, from, to, by, via string) {
	g.AddEdge(&graph.Edge{
		From: from, To: to, Kind: graph.EdgeCalls,
		Meta: map[string]any{
			"synthesized_by": by,
			"provenance":     "heuristic",
			"via":            via,
		},
	})
}
