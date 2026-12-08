package goanalysis

import (
	"go/token"
	"go/types"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Given an interface Runner{ Run() }, a type Good with Run() and a type Bad
// without it, each with a heuristic implements edge to Runner, when go-types
// enrichment runs, then only Good's edge is confirmed; Bad's stays heuristic.
func TestEnrichImplementsConfirmsOnlyMethodSetMatches(t *testing.T) {
	pkg := types.NewPackage("example.com/repo", "repo")
	sig := types.NewSignatureType(nil, nil, nil, nil, nil, false)
	run := types.NewFunc(token.NoPos, pkg, "Run", sig)
	ifaceTN := types.NewTypeName(token.NoPos, pkg, "Runner", nil)
	types.NewNamed(ifaceTN, types.NewInterfaceType([]*types.Func{run}, nil).Complete(), nil)

	goodTN := types.NewTypeName(token.NoPos, pkg, "Good", nil)
	good := types.NewNamed(goodTN, types.NewStruct(nil, nil), nil)
	recv := types.NewVar(token.NoPos, pkg, "g", good)
	good.AddMethod(types.NewFunc(token.NoPos, pkg, "Run", types.NewSignatureType(recv, nil, nil, nil, nil, false)))
	badTN := types.NewTypeName(token.NoPos, pkg, "Bad", nil)
	types.NewNamed(badTN, types.NewStruct(nil, nil), nil)

	const (
		ifaceID = "repo/api.go::Runner"
		goodID  = "repo/good.go::Good"
		badID   = "repo/bad.go::Bad"
	)
	nodesByID := map[string]*graph.Node{
		ifaceID: {ID: ifaceID, Kind: graph.KindInterface, Name: "Runner", FilePath: "repo/api.go", Language: "go"},
		goodID:  {ID: goodID, Kind: graph.KindType, Name: "Good", FilePath: "repo/good.go", Language: "go"},
		badID:   {ID: badID, Kind: graph.KindType, Name: "Bad", FilePath: "repo/bad.go", Language: "go"},
	}
	g := graph.New()
	nodes := make([]*graph.Node, 0, len(nodesByID))
	for _, node := range nodesByID {
		nodes = append(nodes, node)
	}
	g.AddBatch(nodes, []*graph.Edge{
		{From: goodID, To: ifaceID, Kind: graph.EdgeImplements, Confidence: 0.5},
		{From: badID, To: ifaceID, Kind: graph.EdgeImplements, Confidence: 0.5},
	})
	objToNode := map[types.Object]string{ifaceTN: ifaceID, goodTN: goodID, badTN: badID}

	confirmed := newTestProvider(t).enrichImplements(g, objToNode, nodesByID)

	assert.Equal(t, 1, confirmed)
	byFrom := map[string]*graph.Edge{}
	for _, edge := range g.GetInEdges(ifaceID) {
		if edge.Kind == graph.EdgeImplements {
			byFrom[edge.From] = edge
		}
	}
	require.Contains(t, byFrom, goodID)
	require.Contains(t, byFrom, badID)
	assert.Equal(t, 1.0, byFrom[goodID].Confidence, "a real implementation is confirmed")
	assert.Equal(t, 0.5, byFrom[badID].Confidence, "a type without Run must not be confirmed")
	assert.NotEqual(t, "go-types", byFrom[badID].Meta["semantic_source"])
}
