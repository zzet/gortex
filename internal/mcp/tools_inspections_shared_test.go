package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func newInspectionsTestServer(t *testing.T) *Server {
	t.Helper()
	g := graph.New()

	// Dead code: unexported function with zero in-edges (exported
	// names are intentionally skipped by FindDeadCode — they're
	// assumed to be called from outside the indexed code).
	g.AddNode(&graph.Node{
		ID: "p/dead.go::dead", Name: "dead", Kind: graph.KindFunction,
		FilePath: "p/dead.go", StartLine: 4, EndLine: 6, Language: "go",
	})
	// Live function with one caller — not dead.
	g.AddNode(&graph.Node{
		ID: "p/live.go::live", Name: "live", Kind: graph.KindFunction,
		FilePath: "p/live.go", StartLine: 4, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "p/live.go::caller", Name: "caller", Kind: graph.KindFunction,
		FilePath: "p/live.go", StartLine: 10, Language: "go",
	})
	g.AddEdge(&graph.Edge{From: "p/live.go::caller", To: "p/live.go::live", Kind: graph.EdgeCalls})

	// Coverage gap on live (40%).
	g.GetNode("p/live.go::live").Meta = map[string]any{"coverage_pct": 40.0}

	// TODO node.
	g.AddNode(&graph.Node{
		ID: "p/notes.go:42:todo", Kind: graph.KindTodo,
		FilePath: "p/notes.go", StartLine: 42,
		Meta: map[string]any{
			"tag":  "TODO",
			"text": "wire up retries",
		},
	})

	return &Server{
		graph:      g,
		session:    newSessionState(),
		tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)},
		sessions:   newSessionMap(),
		toolScopes: newScopeRegistry(),
	}
}
