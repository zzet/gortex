package mcp

import "github.com/zzet/gortex/internal/graph"

func addEventNode(g graph.Store, id, name, kind string) {
	g.AddNode(&graph.Node{
		ID:   id,
		Kind: graph.KindEvent,
		Name: name,
		Meta: map[string]any{"event_kind": kind, "name": name},
	})
}

func addEmitsEdge(g graph.Store, from, to, method string) {
	e := &graph.Edge{From: from, To: to, Kind: graph.EdgeEmits}
	if method != "" {
		e.Meta = map[string]any{"method": method}
	}
	g.AddEdge(e)
}
