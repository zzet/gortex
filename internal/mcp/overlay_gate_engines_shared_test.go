package mcp

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// gateServer wires a fully constructed server over a base graph — the gate
// handlers walk callers through the query engine, so the engine has to be
// real.
func gateServer(t *testing.T, g *graph.Graph) *Server {
	t.Helper()
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	return NewServer(eng, g, nil, nil, zap.NewNop(), nil)
}

const (
	cgAPIFile = "internal/api/h.go"
	cgAPIID   = cgAPIFile + "::Handle"
	cgDBID    = "internal/db/q.go::Query"
)

// guardsOverlayFixture indexes an api → db call the buffer has since
// removed: the file is re-parsed with the symbol still present but the call
// gone.
func guardsOverlayFixture(t *testing.T) (*Server, *graph.OverlayLayer) {
	t.Helper()
	g := graph.New()
	g.AddNode(&graph.Node{ID: cgAPIID, Name: "Handle", Kind: graph.KindFunction, FilePath: cgAPIFile, Language: "go"})
	g.AddNode(&graph.Node{ID: cgDBID, Name: "Query", Kind: graph.KindFunction, FilePath: "internal/db/q.go", Language: "go"})
	g.AddEdge(&graph.Edge{From: cgAPIID, To: cgDBID, Kind: graph.EdgeCalls, FilePath: cgAPIFile, Line: 7})

	layer := graph.NewOverlayLayer()
	layer.MarkFile(cgAPIFile, false)
	layer.AddNode(cgAPIFile, &graph.Node{
		ID: cgAPIID, Name: "Handle", Kind: graph.KindFunction, FilePath: cgAPIFile, Language: "go",
	})
	return gateServer(t, g), layer
}
