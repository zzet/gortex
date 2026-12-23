package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

const (
	spineHandlerID = "p/handler.go::Handle"
	spineProcessID = "p/service.go::Process"
	spineRetiredID = "p/service.go::Retired"
	spineServiceFl = "p/service.go"
)

// overlaySpineFixture wires a handler-capable server over a two-file base
// graph plus the layer an editor session would push: service.go is
// re-parsed with Process moved down the file and Retired deleted.
func overlaySpineFixture(t *testing.T) (*Server, *graph.OverlayLayer) {
	t.Helper()
	g := graph.New()
	g.AddNode(&graph.Node{ID: spineHandlerID, Name: "Handle", Kind: graph.KindFunction, FilePath: "p/handler.go", Language: "go", StartLine: 5})
	g.AddNode(&graph.Node{ID: spineProcessID, Name: "Process", Kind: graph.KindFunction, FilePath: spineServiceFl, Language: "go", StartLine: 7})
	g.AddNode(&graph.Node{ID: spineRetiredID, Name: "Retired", Kind: graph.KindFunction, FilePath: spineServiceFl, Language: "go", StartLine: 30})
	g.AddEdge(&graph.Edge{From: spineHandlerID, To: spineProcessID, Kind: graph.EdgeCalls})
	g.AddEdge(&graph.Edge{From: spineHandlerID, To: spineRetiredID, Kind: graph.EdgeCalls})

	layer := graph.NewOverlayLayer()
	layer.MarkFile(spineServiceFl, false)
	layer.AddNode(spineServiceFl, &graph.Node{
		ID: spineProcessID, Name: "Process", Kind: graph.KindFunction,
		FilePath: spineServiceFl, Language: "go", StartLine: 70,
	})
	layer.MarkRemoved("Retired", spineRetiredID)

	srv := &Server{
		graph:      g,
		session:    newSessionState(),
		sessions:   newSessionMap(),
		tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)},
		toolScopes: newScopeRegistry(),
	}
	return srv, layer
}
