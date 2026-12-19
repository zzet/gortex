package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// seedClosureGraph injects a small dependency chain onto the server's
// graph: a.go::A -> b.go::B -> c.go::C via calls, plus a.go::A
// references d.go::D. Returns nothing; the test reads it back through
// the context_closure tool.
func seedClosureGraph(t *testing.T, srv *Server) {
	t.Helper()
	g := srv.graph
	add := func(id, name, file string, start, end int) {
		g.AddNode(&graph.Node{
			ID: id, Kind: graph.KindFunction, Name: name, FilePath: file,
			Language: "go", StartLine: start, EndLine: end,
			Meta: map[string]any{"signature": "func " + name + "()"},
		})
	}
	add("a.go::A", "A", "a.go", 1, 3)
	add("b.go::B", "B", "b.go", 1, 3)
	add("c.go::C", "C", "c.go", 1, 3)
	add("d.go::D", "D", "d.go", 1, 3)
	g.AddNode(&graph.Node{ID: "a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "a.go", Language: "go"})

	g.AddEdge(&graph.Edge{From: "a.go::A", To: "b.go::B", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 2})
	g.AddEdge(&graph.Edge{From: "b.go::B", To: "c.go::C", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 2})
	g.AddEdge(&graph.Edge{From: "a.go::A", To: "d.go::D", Kind: graph.EdgeReferences, FilePath: "a.go", Line: 2})
	// The file node a.go "defines" A so a file seed resolves to A.
	g.AddEdge(&graph.Edge{From: "a.go", To: "a.go::A", Kind: graph.EdgeDefines, FilePath: "a.go", Line: 1})
}
