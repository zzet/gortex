package mcp

import "github.com/zzet/gortex/internal/graph"

func addContractNode(g graph.Store, id, ctype string, meta map[string]any) {
	full := map[string]any{"type": ctype, "role": "provider"}
	for k, v := range meta {
		full[k] = v
	}
	g.AddNode(&graph.Node{
		ID: id, Kind: graph.KindContract, Name: id, Language: "contract", Meta: full,
	})
}

func addHandlesRouteEdge(g graph.Store, from, to, file string, line int) {
	g.AddEdge(&graph.Edge{
		From: from, To: to, Kind: graph.EdgeHandlesRoute,
		FilePath: file, Line: line,
	})
}
