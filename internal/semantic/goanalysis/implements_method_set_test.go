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

// Given heuristic implements edges from an interface that embeds another
// (Ext embeds Base), and into a generic interface (Getter[T]) from a generic
// type (Box[T]) and from a type whose method fixes T (IntBox), when the pass
// runs, then go/types verifies and confirms each of them, while a type with
// the right method name but the wrong signature (StrBox against Sized) stays
// heuristic. Both kinds only confirm: no interface-to-interface edge and no
// generic-instantiation edge is added where none existed.
func TestEnrichImplementsConfirmsEmbeddedAndGenericInterfaces(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/generic")
	writeFile(t, root, "main.go", `package main

type Base interface{ Close() error }

type Ext interface {
	Base
	Name() string
}

type Getter[T any] interface{ Get() T }

type Box[T any] struct{ v T }

func (b Box[T]) Get() T { return b.v }

type IntBox struct{}

func (IntBox) Get() int { return 1 }

type Sized interface{ Size() int }

type StrBox struct{}

func (StrBox) Size() string { return "" }

type Other interface{ Close() error }

type Lister[T any] interface{ Get() T }
`)
	node := func(name string, kind graph.NodeKind, line int) *graph.Node {
		return &graph.Node{ID: "main.go::" + name, Kind: kind, Name: name, FilePath: "main.go", StartLine: line, EndLine: line, Language: "go"}
	}
	g := graph.New()
	for _, n := range []*graph.Node{
		node("Base", graph.KindInterface, 3), node("Ext", graph.KindInterface, 5),
		node("Getter", graph.KindInterface, 10), node("Box", graph.KindType, 12),
		node("IntBox", graph.KindType, 16), node("Sized", graph.KindInterface, 20),
		node("StrBox", graph.KindType, 22), node("Other", graph.KindInterface, 26),
		node("Lister", graph.KindInterface, 28),
	} {
		g.AddNode(n)
	}
	heuristic := [][2]string{{"Ext", "Base"}, {"Box", "Getter"}, {"IntBox", "Getter"}, {"StrBox", "Sized"}}
	for _, pair := range heuristic {
		g.AddEdge(&graph.Edge{From: "main.go::" + pair[0], To: "main.go::" + pair[1], Kind: graph.EdgeImplements, FilePath: "main.go", Confidence: 0.5})
	}

	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)

	implements := func(from, to string) *graph.Edge {
		for _, e := range g.GetOutEdges("main.go::" + from) {
			if e.Kind == graph.EdgeImplements && e.To == "main.go::"+to {
				return e
			}
		}
		return nil
	}
	for _, pair := range heuristic[:3] {
		edge := implements(pair[0], pair[1])
		require.NotNil(t, edge, "%s -> %s", pair[0], pair[1])
		assert.Equal(t, 1.0, edge.Confidence, "%s -> %s is verified", pair[0], pair[1])
		assert.Equal(t, "go-types", edge.Meta["semantic_source"])
	}
	assert.Equal(t, 0.5, implements("StrBox", "Sized").Confidence, "Size() string does not satisfy Size() int")
	assert.Nil(t, implements("Ext", "Other"), "a method-set superset between interfaces adds no edge")
	assert.Nil(t, implements("Base", "Other"))
	assert.Nil(t, implements("IntBox", "Lister"), "a generic instantiation match adds no edge")
	assert.Nil(t, implements("Box", "Lister"))
}
