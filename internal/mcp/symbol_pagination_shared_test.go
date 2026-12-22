package mcp

import (
	"fmt"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func symbolLifecycleServer(t *testing.T) (*Server, *orderedBackend, mcplib.CallToolRequest) {
	t.Helper()
	g := graph.New()
	backend := newOrderedBackend()
	for i := range 24 {
		id := fmt.Sprintf("repo/f%d.go::Opaque%d", i, i)
		g.AddNode(&graph.Node{ID: id, Name: fmt.Sprintf("Opaque%d", i), QualName: fmt.Sprintf("pkg.Opaque%d", i), Kind: graph.KindFunction, FilePath: fmt.Sprintf("repo/f%d.go", i), StartLine: i + 1, RepoPrefix: "repo", Meta: map[string]any{"signature": "func Opaque()", "doc": "not retained"}})
		backend.put("needle", id)
	}
	engine := query.NewEngine(g)
	engine.SetSearch(backend)
	engine.SetRerank(nil)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	req.Params.Arguments = map[string]any{"query": "Needle", "limit": 4, "max_bytes": 0}
	return NewServer(engine, g, nil, nil, zap.NewNop(), nil), backend, req
}
