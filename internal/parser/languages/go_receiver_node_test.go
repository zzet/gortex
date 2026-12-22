package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const receiverNodeSource = `package foo

type Server struct{ n int }

func (s *Server) Handle(x int) int {
	y := s.n
	use(s)
	return x + y
}

func use(*Server) {}
`

// receiverEdge returns the one edge of kind from id, or fails.
func receiverEdge(t *testing.T, fix *extractedFixture, id string, kind graph.EdgeKind) *graph.Edge {
	t.Helper()
	var found []*graph.Edge
	for _, e := range fix.edgesByOwner[id] {
		if e.Kind == kind {
			found = append(found, e)
		}
	}
	require.Len(t, found, 1, "%s edges from %s", kind, id)
	return found[0]
}

// Given a method with a named pointer receiver and one parameter, when the Go
// extractor runs, then the receiver is a KindParam node marked receiver=true
// with its type and no position, linked to the method by member_of (not
// param_of) and with no typed_as edge (its type stays in Meta), and the
// parameter keeps position 0 and its param_of edge.
func TestGoReceiverIsAParamNodeOfItsMethod(t *testing.T) {
	fix := runGoExtract(t, receiverNodeSource)
	const method = "pkg/foo.go::Server.Handle"
	recv := fix.nodesByID[method+"#param:s"]
	require.NotNil(t, recv)
	assert.Equal(t, graph.KindParam, recv.Kind)
	assert.Equal(t, "s", recv.Name)
	assert.Equal(t, 5, recv.StartLine)
	assert.Equal(t, map[string]any{"receiver": true, "type": "Server"}, recv.Meta)
	member := receiverEdge(t, fix, recv.ID, graph.EdgeMemberOf)
	assert.Equal(t, method, member.To)
	for _, e := range fix.edgesByOwner[recv.ID] {
		assert.NotEqual(t, graph.EdgeParamOf, e.Kind, "a receiver is no declared parameter")
		assert.NotEqual(t, graph.EdgeTypedAs, e.Kind, "the method's member_of already ties the receiver to its type")
	}
	x := fix.nodesByID[method+"#param:x"]
	require.NotNil(t, x)
	assert.Equal(t, 0, x.Meta["position"])
	assert.Equal(t, method, receiverEdge(t, fix, x.ID, graph.EdgeParamOf).To)
}

// Given methods whose receiver is unnamed (pointer or value) or blank, and a
// function whose parameter is named like a receiver, when the Go extractor
// runs, then none of them has a receiver node, and the function's parameter
// is an ordinary parameter.
func TestGoReceiverNodeOnlyForANamedReceiver(t *testing.T) {
	fix := runGoExtract(t, `package foo

type Server struct{}

func (*Server) A() {}
func (Server) B()  {}
func (_ *Server) C() {}
func F(s *Server) {}
`)
	for _, n := range fix.nodesByKind[graph.KindParam] {
		assert.NotContains(t, n.Meta, "receiver", n.ID)
	}
	s := fix.nodesByID["pkg/foo.go::F#param:s"]
	require.NotNil(t, s)
	assert.Equal(t, 0, s.Meta["position"])
	assert.Equal(t, "pkg/foo.go::F", receiverEdge(t, fix, s.ID, graph.EdgeParamOf).To)
	assert.Len(t, fix.nodesByKind[graph.KindParam], 1)
}

// Given a method of a generic type, and a method without a body, when the Go
// extractor runs, then each named receiver gets its node under the method's
// own ID, with the bare type name in Meta.
func TestGoReceiverNodeForGenericAndBodylessMethods(t *testing.T) {
	fix := runGoExtract(t, `package foo

type cache[T any] struct{ v T }

func (c *cache[T]) Get() T { return c.v }

type Asm struct{}

func (a Asm) Fast() int
`)
	for id, typ := range map[string]string{
		"pkg/foo.go::cache[T].Get#param:c": "cache",
		"pkg/foo.go::Asm.Fast#param:a":     "Asm",
	} {
		recv := fix.nodesByID[id]
		require.NotNil(t, recv, id)
		assert.Equal(t, true, recv.Meta["receiver"], id)
		assert.Equal(t, typ, recv.Meta["type"], id)
	}
}

// Given a method whose receiver type has no plain type name (a map, which
// parses although it does not compile), when the Go extractor runs, then the
// receiver still gets its node, with no type in Meta.
func TestGoReceiverNodeWithoutATypeName(t *testing.T) {
	fix := runGoExtract(t, `package foo

func (m map[string]int) Len() int { return len(m) }
`)
	var recv *graph.Node
	for _, n := range fix.nodesByKind[graph.KindParam] {
		if n.Name == "m" {
			recv = n
		}
	}
	require.NotNil(t, recv)
	assert.Equal(t, map[string]any{"receiver": true}, recv.Meta)
}

// Given a method body that reads its receiver and passes it on, when the Go
// extractor runs, then the dataflow edges for those reads start at the
// receiver node, and no dataflow edge from the method names unresolved::s.
func TestGoReceiverReadsBindToTheReceiverNode(t *testing.T) {
	fix := runGoExtract(t, receiverNodeSource)
	const recv = "pkg/foo.go::Server.Handle#param:s"
	fromRecv := 0
	for _, kind := range []graph.EdgeKind{graph.EdgeValueFlow, graph.EdgeArgOf} {
		for _, e := range fix.edgesByKind[kind] {
			assert.NotEqual(t, "unresolved::s", e.From, "%s edge %+v", kind, e)
			assert.NotEqual(t, "unresolved::s", e.To, "%s edge %+v", kind, e)
			if e.From == recv {
				fromRecv++
			}
		}
	}
	assert.Positive(t, fromRecv, "dataflow from the receiver's reads")
}
