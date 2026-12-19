package mcp

import "github.com/zzet/gortex/internal/graph"

const (
	parameterImpactType  = "model.go::Request"
	parameterImpactOwner = "handler.go::Handle"
	parameterImpactArg   = parameterImpactOwner + "#param:r"
)

// A cross-file inferred annotation has visible ownership but no semantic proof.
func addUnverifiedParameter(g *graph.Graph) {
	g.AddBatch([]*graph.Node{
		{ID: parameterImpactOwner, Kind: graph.KindFunction, Name: "Handle", FilePath: "handler.go"},
		{ID: parameterImpactArg, Kind: graph.KindParam, Name: "r", FilePath: "handler.go", Meta: map[string]any{"type": "Request"}},
	}, []*graph.Edge{
		{From: parameterImpactArg, To: parameterImpactType, Kind: graph.EdgeTypedAs, FilePath: "handler.go", Origin: graph.OriginASTInferred, Confidence: .8},
		{From: parameterImpactArg, To: parameterImpactOwner, Kind: graph.EdgeParamOf, FilePath: "handler.go", Origin: graph.OriginASTResolved, Confidence: 1},
	})
}

func parameterImpactGraph() *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: parameterImpactType, Kind: graph.KindType, Name: "Request", FilePath: "model.go"})
	addUnverifiedParameter(g)
	return g
}
