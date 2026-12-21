package mcp

import "github.com/zzet/gortex/internal/graph"

func newTestNode(id, name string, kind graph.NodeKind, path string, line int) *graph.Node {
	return &graph.Node{
		ID:        id,
		Name:      name,
		Kind:      kind,
		FilePath:  path,
		StartLine: line,
		EndLine:   line + 5,
		Meta:      map[string]any{"signature": "func " + name + "()"},
	}
}
