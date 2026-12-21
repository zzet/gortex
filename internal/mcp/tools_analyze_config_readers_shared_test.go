package mcp

import "github.com/zzet/gortex/internal/graph"

func addConfigKeyNode(g graph.Store, id, name, source string) {
	g.AddNode(&graph.Node{
		ID:   id,
		Kind: graph.KindConfigKey,
		Name: name,
		Meta: map[string]any{"key": name, "source": source},
	})
}

func addReadConfigEdge(g graph.Store, from, to string) {
	g.AddEdge(&graph.Edge{From: from, To: to, Kind: graph.EdgeReadsConfig})
}
