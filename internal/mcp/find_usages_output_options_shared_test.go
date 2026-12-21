package mcp

import (
	"encoding/json"
	"fmt"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// usagesLimitServer builds a server whose graph references `Hot` from
// callerCount distinct call sites, one caller per file, so the limit
// tests can count returned usage rows exactly.
func usagesLimitServer(t *testing.T, callerCount int) (srv *Server, hotID string) {
	t.Helper()
	g := graph.New()
	hot := &graph.Node{ID: "pkg/hot.go::Hot", Kind: graph.KindFunction, Name: "Hot", FilePath: "pkg/hot.go", StartLine: 1}
	g.AddNode(hot)
	for i := 0; i < callerCount; i++ {
		file := fmt.Sprintf("pkg/use%d.go", i)
		caller := &graph.Node{
			ID: fmt.Sprintf("%s::Use%d", file, i), Kind: graph.KindFunction,
			Name: fmt.Sprintf("Use%d", i), FilePath: file, StartLine: 3,
		}
		g.AddNode(caller)
		g.AddEdge(&graph.Edge{From: caller.ID, To: hot.ID, Kind: graph.EdgeCalls, FilePath: file, Line: 5})
	}
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	return NewServer(eng, g, nil, nil, zap.NewNop(), nil), hot.ID
}

type usagesLimitResponse struct {
	Edges        []*graph.Edge       `json:"edges"`
	Nodes        []json.RawMessage   `json:"nodes"`
	TotalEdges   int                 `json:"total_edges"`
	Truncated    bool                `json:"truncated"`
	UsageSummary *query.UsageSummary `json:"usage_summary"`
}
