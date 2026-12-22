package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const namedResultsSource = `package foo

type H func() (r int)

type I interface {
	M() (q int)
}

func F(x int) (n int, err error) {
	y := n
	_ = y
	_ = func() (lr int) {
		_ = func() (nr int) { return }
		return
	}
	return
}

func G() (int, error) { return 0, nil }

func B() (_ int) { return }

func Asm() (s int)
`

// Given a function with a declared parameter and two named results, a
// bodyless function with a named result, functions with unnamed and blank
// results, a function type and an interface method with named results, and
// a top-level literal and a nested literal with named results, when the Go
// extractor runs, then each named result of a declaration is a KindParam
// node marked result=true with its type and no position, linked to its owner
// by member_of only, and the others get no node (a literal's bindings are
// left out). The declared parameter keeps position 0 and its param_of edge.
func TestGoNamedResultsAreResultNodes(t *testing.T) {
	fix := runGoExtract(t, namedResultsSource)
	const fn = "pkg/foo.go::F"
	want := map[string]struct {
		owner, typ string
		line       int
	}{
		fn + "#param:n":           {fn, "int", 9},
		fn + "#param:err":         {fn, "error", 9},
		"pkg/foo.go::Asm#param:s": {"pkg/foo.go::Asm", "int", 23},
	}
	var results []string
	for _, n := range fix.nodesByKind[graph.KindParam] {
		if n.Meta["result"] == true {
			results = append(results, n.ID)
		}
	}
	assert.ElementsMatch(t, []string{fn + "#param:n", fn + "#param:err", "pkg/foo.go::Asm#param:s"}, results)
	for id, w := range want {
		n := fix.nodesByID[id]
		require.NotNil(t, n, id)
		assert.Equal(t, w.line, n.StartLine, id)
		assert.Equal(t, map[string]any{"result": true, "type": w.typ}, n.Meta, id)
		assert.Equal(t, w.owner, receiverEdge(t, fix, id, graph.EdgeMemberOf).To, id)
		for _, e := range fix.edgesByOwner[id] {
			assert.NotEqual(t, graph.EdgeParamOf, e.Kind, "a result is no declared parameter: %s", id)
			assert.NotEqual(t, graph.EdgeTypedAs, e.Kind, "a result's type stays in Meta: %s", id)
		}
	}
	for _, name := range []string{"r", "q", "lr", "nr", "_"} {
		for _, n := range fix.nodesByKind[graph.KindParam] {
			assert.NotEqual(t, name, n.Name, "no node for result %s: %s", name, n.ID)
		}
	}
	x := fix.nodesByID[fn+"#param:x"]
	require.NotNil(t, x)
	assert.Equal(t, 0, x.Meta["position"])
	assert.Equal(t, fn, receiverEdge(t, fix, x.ID, graph.EdgeParamOf).To)
}

// Given a function whose body reads its named result n into a local, when
// the Go extractor runs, then the dataflow edge starts at the result node,
// and no dataflow edge names unresolved::n.
func TestGoNamedResultReadsBindToTheResultNode(t *testing.T) {
	fix := runGoExtract(t, namedResultsSource)
	const result = "pkg/foo.go::F#param:n"
	fromResult := false
	for _, e := range fix.edgesByKind[graph.EdgeValueFlow] {
		assert.NotEqual(t, "unresolved::n", e.From, "%+v", e)
		if e.From == result && e.To == "pkg/foo.go::F#local:y@+2" {
			fromResult = true
		}
	}
	assert.True(t, fromResult, "value_flow n -> y starts at the result node")
}
