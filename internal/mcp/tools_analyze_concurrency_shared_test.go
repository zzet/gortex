package mcp

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// concurrencyServer wires a Server around a hand-built graph so the
// tests can pin exactly which spawn / send / write / call edges
// exist. The fixture is intentionally graph-level (not source-level)
// because the analyzers are language-agnostic and run on edges, not
// on parser output.
func concurrencyServer(t *testing.T) *Server {
	t.Helper()
	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	eng := query.NewEngine(g)
	return NewServer(eng, g, idx, nil, zap.NewNop(), nil)
}

func addFn(g graph.Store, id, name, path string) {
	g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: name, FilePath: path, Language: "go"})
}

func addField(g graph.Store, id, name, path string) {
	g.AddNode(&graph.Node{ID: id, Kind: graph.KindField, Name: name, FilePath: path, Language: "go"})
}

func addEdge(g graph.Store, from, to string, kind graph.EdgeKind, path string, line int) {
	g.AddEdge(&graph.Edge{From: from, To: to, Kind: kind, FilePath: path, Line: line, Confidence: 1})
}
