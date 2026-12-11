package goanalysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Given a method that reads its named receiver on two lines, and a function
// whose parameter has the receiver's name, when the provider applies, then
// the receiver's reads are a references edge from the method to its receiver
// node (the pass records the first use line of a caller, target and kind),
// and the function's parameter reads still go to the function's own
// parameter node.
func TestGoReceiverUsesLinkToTheReceiverNode(t *testing.T) {
	const (
		method   = "pkg/a/a.go::S.M"
		receiver = method + "#param:s"
		function = "pkg/a/a.go::F"
		param    = function + "#param:s"
	)
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/recv")
	writeFile(t, root, "pkg/a/a.go", `package a

type S struct{ n int }

func (s *S) M() int {
	if s == nil {
		return 0
	}
	return s.n
}

func F(s *S) int { return s.n }
`)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "pkg/a/a.go::S", Kind: graph.KindType, Name: "S", FilePath: "pkg/a/a.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "pkg/a/a.go::S.n", Kind: graph.KindField, Name: "n", FilePath: "pkg/a/a.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: method, Kind: graph.KindMethod, Name: "M", FilePath: "pkg/a/a.go", StartLine: 5, EndLine: 10, Language: "go"},
		{ID: receiver, Kind: graph.KindParam, Name: "s", FilePath: "pkg/a/a.go", StartLine: 5, EndLine: 5, Language: "go", Meta: map[string]any{"receiver": true}},
		{ID: function, Kind: graph.KindFunction, Name: "F", FilePath: "pkg/a/a.go", StartLine: 12, EndLine: 12, Language: "go"},
		{ID: param, Kind: graph.KindParam, Name: "s", FilePath: "pkg/a/a.go", StartLine: 12, EndLine: 12, Language: "go", Meta: map[string]any{"position": 0}},
	}, nil)
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	lines := func(from, to string) []int {
		var out []int
		for _, e := range g.GetOutEdges(from) {
			if e.To == to && e.Kind == graph.EdgeReferences {
				out = append(out, e.Line)
			}
		}
		return out
	}
	assert.Contains(t, lines(method, receiver), 6)
	assert.Empty(t, lines(method, param))
	assert.Equal(t, []int{12}, lines(function, param))
	assert.Empty(t, lines(function, receiver))
}

// Given a method of a generic type that reads its named receiver, when the
// provider applies, then the read is NOT linked to the receiver node. This
// records a known limit, not the wanted result: the node's owner ID keeps the
// type arguments (Box[T].Get), while the expected owner from the AST drops
// them (Box.Get), so the definition match finds no owner. Params and locals
// of generic methods have the same gap. Normalizing type arguments in the
// owner match is a separate change; this test changes with it.
func TestGoReceiverUsesOfAGenericTypeStayUnlinked(t *testing.T) {
	const (
		method   = "pkg/a/a.go::Box[T].Get"
		receiver = method + "#param:b"
	)
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/recv")
	writeFile(t, root, "pkg/a/a.go", `package a

type Box[T any] struct{ v T }

func (b *Box[T]) Get() T {
	return b.v
}
`)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "pkg/a/a.go::Box", Kind: graph.KindType, Name: "Box", FilePath: "pkg/a/a.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "pkg/a/a.go::Box.v", Kind: graph.KindField, Name: "v", FilePath: "pkg/a/a.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: method, Kind: graph.KindMethod, Name: "Get", FilePath: "pkg/a/a.go", StartLine: 5, EndLine: 7, Language: "go"},
		{ID: receiver, Kind: graph.KindParam, Name: "b", FilePath: "pkg/a/a.go", StartLine: 5, EndLine: 5, Language: "go", Meta: map[string]any{"receiver": true}},
	}, nil)
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	for _, e := range g.GetInEdges(receiver) {
		assert.NotEqual(t, graph.EdgeReferences, e.Kind, "generic receiver read linked: %+v", e)
	}
}
