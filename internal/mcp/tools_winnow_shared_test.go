package mcp

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// buildWinnowGraph creates a tiny deterministic graph with four functions
// across two files and language tags. Edges are shaped so fan-in /
// fan-out differ per node, which lets tests assert ordering by the
// structural axes.
func buildWinnowGraph(t *testing.T) *Server {
	t.Helper()

	g := graph.New()
	addFn := func(id, name, file, lang string) {
		g.AddNode(&graph.Node{
			ID: id, Kind: graph.KindFunction,
			Name: name, FilePath: file, Language: lang,
			StartLine: 1, EndLine: 10,
		})
	}
	addFn("svc/auth.go::Login", "Login", "svc/auth.go", "go")
	addFn("svc/auth.go::Logout", "Logout", "svc/auth.go", "go")
	addFn("svc/auth.go::validateToken", "validateToken", "svc/auth.go", "go")
	addFn("handlers/user.go::HandleUser", "HandleUser", "handlers/user.go", "go")
	// A TS node to exercise the language filter.
	g.AddNode(&graph.Node{
		ID: "web/api.ts::fetchUser", Kind: graph.KindFunction,
		Name: "fetchUser", FilePath: "web/api.ts", Language: "typescript",
		StartLine: 1, EndLine: 5,
	})

	// Call graph: HandleUser -> Login -> validateToken (x2 refs)
	g.AddEdge(&graph.Edge{From: "handlers/user.go::HandleUser", To: "svc/auth.go::Login", Kind: graph.EdgeCalls})
	g.AddEdge(&graph.Edge{From: "svc/auth.go::Login", To: "svc/auth.go::validateToken", Kind: graph.EdgeCalls})
	g.AddEdge(&graph.Edge{From: "svc/auth.go::Logout", To: "svc/auth.go::validateToken", Kind: graph.EdgeCalls})
	g.AddEdge(&graph.Edge{From: "svc/auth.go::HandleUser", To: "svc/auth.go::validateToken", Kind: graph.EdgeReferences})

	eng := query.NewEngine(g)
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)
	// Seed community membership so community-filter tests have data.
	installCommunitiesForTest(srv, &analysis.CommunityResult{
		NodeToComm: map[string]string{
			"svc/auth.go::Login":           "community-0",
			"svc/auth.go::Logout":          "community-0",
			"svc/auth.go::validateToken":   "community-0",
			"handlers/user.go::HandleUser": "community-1",
		},
		Communities: []analysis.Community{
			{ID: "community-0", Label: "authz"},
			{ID: "community-1", Label: "handlers"},
		},
	})
	return srv
}
