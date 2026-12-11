package goanalysis

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// literalUseGraph extracts src as pkg/a/a.go with the Go extractor, applies
// the provider, and returns the graph.
func literalUseGraph(t *testing.T, src string) *graph.Graph {
	t.Helper()
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/lit")
	writeFile(t, root, "pkg/a/a.go", src)
	result, err := languages.NewGoExtractor().Extract("pkg/a/a.go", []byte(src))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	_, err = newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	return g
}

// referenceLines returns the lines of the references edges from from to to.
func referenceLines(g *graph.Graph, from, to string) []int {
	var out []int
	for _, e := range g.GetOutEdges(from) {
		if e.To == to && e.Kind == graph.EdgeReferences {
			out = append(out, e.Line)
		}
	}
	return out
}

// sortedReferenceLines returns referenceLines sorted.
func sortedReferenceLines(g *graph.Graph, from, to string) []int {
	lines := referenceLines(g, from, to)
	sort.Ints(lines)
	return lines
}

// Given a function with named results n and err, and a function literal two
// lines below whose own result is also named n, when the extractor and the
// provider run, then reads of n and err link to their result nodes (the pass
// records the first use line of a caller, target and kind), and the
// literal's n, which has no node, links to no n: it is another variable.
func TestGoNamedResultUsesLinkToTheResultNodes(t *testing.T) {
	const fn = "pkg/a/a.go::F"
	g := literalUseGraph(t, `package a

func F(x int) (n int, err error) {
	n = x
	f := func() (n int) {
		n = 2
		return n
	}
	_ = f
	return n, err
}
`)
	require.NotNil(t, g.GetNode(fn+"#param:n"))
	n := referenceLines(g, fn, fn+"#param:n")
	assert.Contains(t, n, 4)
	assert.NotContains(t, n, 6, "the literal's n is another variable")
	assert.NotContains(t, n, 7, "the literal's n is another variable")
	assert.Contains(t, referenceLines(g, fn, fn+"#param:err"), 10)
}

// Given a function whose named result out is set and read at the top level
// and shadowed by a local out in an inner block, when the extractor and the
// provider run, then the outer uses link to the result node and the inner
// read to the local, never the other way round, even when the local is
// declared on the result's line.
func TestGoNamedResultReadBesideAShadowingLocalLinksToTheResult(t *testing.T) {
	const fn = "pkg/a/a.go::F"
	g := literalUseGraph(t, `package a

func F(x int) (out int) {
	out = x
	if x > 0 {
		out := 2
		return out
	}
	return out
}

func G() (v int) { if true { v := 1; _ = v }; return v }
`)
	result, local := fn+"#param:out", fn+"#local:out@+4"
	require.NotNil(t, g.GetNode(result))
	require.NotNil(t, g.GetNode(local))
	assert.Contains(t, referenceLines(g, fn, result), 4)
	assert.NotContains(t, referenceLines(g, fn, result), 7)
	assert.Equal(t, []int{7}, sortedReferenceLines(g, fn, local))
	const gn = "pkg/a/a.go::G"
	result, local = gn+"#param:v", gn+"#local:v@+1"
	require.NotNil(t, g.GetNode(result))
	require.NotNil(t, g.GetNode(local))
	assert.Equal(t, []int{12}, sortedReferenceLines(g, gn, result), "a result and a local on one line")
	assert.Equal(t, []int{12}, sortedReferenceLines(g, gn, local))
}

// Given a method of a generic type with a named result, when the provider
// applies, then the result's reads are NOT linked. This records the known
// limit receivers and params share, not the wanted result: the node's owner
// keeps the type arguments (Box[T].Get), the expected owner from the AST
// drops them (Box.Get), and the owner check refuses the match.
func TestGoNamedResultOfAGenericTypeStaysUnlinked(t *testing.T) {
	const result = "pkg/a/a.go::Box[T].Get#param:v"
	g := literalUseGraph(t, `package a

type Box[T any] struct{ w T }

func (b *Box[T]) Get() (v T) {
	v = b.w
	return v
}
`)
	require.NotNil(t, g.GetNode(result))
	for _, e := range g.GetInEdges(result) {
		assert.NotEqual(t, graph.EdgeReferences, e.Kind, "generic result read linked: %+v", e)
	}
}

// Given a function whose local `var g = func() {...}` holds a nested literal
// that names a param and a result like the function's own, when the extractor
// and the provider run, then the nested literal's reads link to nothing and
// only the function's own reads link to its param and result: a literal in a
// var declaration is a literal like any other.
func TestGoNestedLiteralInALocalVarDeclStaysUnmapped(t *testing.T) {
	const fn = "pkg/a/a.go::F"
	g := literalUseGraph(t, `package a

func F(x int) (err error) {
	var g = func() { h := func(x int) (err error) { _ = x; return err }; _ = h }
	_ = g
	_ = x
	return err
}
`)
	require.NotNil(t, g.GetNode(fn+"#param:x"))
	require.NotNil(t, g.GetNode(fn+"#param:err"))
	assert.Equal(t, []int{6}, sortedReferenceLines(g, fn, fn+"#param:x"))
	assert.Equal(t, []int{7}, sortedReferenceLines(g, fn, fn+"#param:err"))
}
