package lsp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestIsPropertyDecorator(t *testing.T) {
	for to, want := range map[string]bool{
		"annotation::python::property":                         true,
		"repo/annotation::python::property":                    true,
		"annotation::python::cached_property":                  true,
		"annotation::python::functools.cached_property":        true,
		"annotation::python::classmethod":                      false,
		"annotation::python::value.setter":                     false,
		"annotation::python::app.route":                        false,
		"annotation::python::my_property":                      false,
		"unresolved::annotation::python::abc.abstractproperty": false,
	} {
		assert.Equal(t, want, isPropertyDecorator(to), to)
	}
}

// propertyGraph is shapes.py from the ty call-hierarchy repro: a getter and
// a function that reads it. The read is an attribute access, so the AST
// layer has no call edge for it.
func propertyGraph() *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "shapes.py::Item", Kind: graph.KindType, Name: "Item",
		FilePath: "shapes.py", StartLine: 1, EndLine: 4, Language: "python"})
	g.AddNode(&graph.Node{ID: "shapes.py::Item.value", Kind: graph.KindMethod, Name: "value",
		FilePath: "shapes.py", StartLine: 3, EndLine: 4, Language: "python"})
	g.AddEdge(&graph.Edge{From: "shapes.py::Item.value", To: "shapes.py::Item", Kind: graph.EdgeMemberOf})
	g.AddEdge(&graph.Edge{From: "shapes.py::Item.value", To: "annotation::python::property",
		Kind: graph.EdgeAnnotated, FilePath: "shapes.py", Line: 2})
	g.AddNode(&graph.Node{ID: "shapes.py::Item.plain", Kind: graph.KindMethod, Name: "plain",
		FilePath: "shapes.py", StartLine: 5, EndLine: 6, Language: "python"})
	g.AddEdge(&graph.Edge{From: "shapes.py::Item.plain", To: "shapes.py::Item", Kind: graph.EdgeMemberOf})
	g.AddNode(&graph.Node{ID: "shapes.py::read_property", Kind: graph.KindFunction, Name: "read_property",
		FilePath: "shapes.py", StartLine: 9, EndLine: 10, Language: "python"})
	return g
}

const propertySource = "class Item:\n" +
	"    @property\n" +
	"    def value(self):\n" +
	"        return 1\n" +
	"    def plain(self):\n" +
	"        return 2\n" +
	"\n" +
	"\n" +
	"def read_property(item):\n" +
	"    return item.value\n"

func TestPropertyGetters(t *testing.T) {
	g := propertyGraph()
	nodes := []*graph.Node{g.GetNode("shapes.py::Item.value"), g.GetNode("shapes.py::Item.plain"),
		g.GetNode("shapes.py::read_property")}

	p := &Provider{spec: &ServerSpec{OutgoingCallsOmitPropertyReads: true}}
	assert.Equal(t, map[string]bool{"shapes.py::Item.value": true}, p.propertyGetters(g, nodes))

	p.spec = &ServerSpec{}
	assert.Nil(t, p.propertyGetters(g, nodes), "a server whose outgoing side lists property reads asks nothing extra")
	assert.True(t, SpecByName("ty").OutgoingCallsOmitPropertyReads)
	assert.False(t, SpecByName("pyright").OutgoingCallsOmitPropertyReads)
}

// tyLikePropertyServer answers call hierarchy the way ty 1.3.0 does for
// propertySource: outgoingCalls of read_property is empty, incomingCalls of
// the value getter lists read_property with the read's range.
func tyLikePropertyServer(server *fakeLSPServer, repoRoot string) (incoming *atomic.Int64) {
	incoming = &atomic.Int64{}
	uri := pathToURI(filepath.Join(repoRoot, "shapes.py"))
	item := func(name string, line, col int) CallHierarchyItem {
		sel := Range{Start: Position{Line: line, Character: col}, End: Position{Line: line, Character: col + len(name)}}
		return CallHierarchyItem{Name: name, URI: uri, Range: sel, SelectionRange: sel}
	}
	server.handle("textDocument/hover", func(json.RawMessage) (any, *jsonRPCError) { return nil, nil })
	server.handle("textDocument/prepareCallHierarchy", func(params json.RawMessage) (any, *jsonRPCError) {
		var req struct {
			Position Position `json:"position"`
		}
		_ = json.Unmarshal(params, &req)
		switch req.Position.Line {
		case 2:
			return []CallHierarchyItem{item("value", 2, 8)}, nil
		case 4:
			return []CallHierarchyItem{item("plain", 4, 8)}, nil
		case 8:
			return []CallHierarchyItem{item("read_property", 8, 4)}, nil
		}
		return nil, nil
	})
	server.handle("callHierarchy/outgoingCalls", func(json.RawMessage) (any, *jsonRPCError) {
		return nil, nil
	})
	server.handle("callHierarchy/incomingCalls", func(params json.RawMessage) (any, *jsonRPCError) {
		incoming.Add(1)
		var req struct {
			Item CallHierarchyItem `json:"item"`
		}
		_ = json.Unmarshal(params, &req)
		if req.Item.Name != "value" {
			return []CallHierarchyIncomingCall{}, nil
		}
		return []CallHierarchyIncomingCall{{
			From:       item("read_property", 8, 4),
			FromRanges: []Range{{Start: Position{Line: 9, Character: 16}, End: Position{Line: 9, Character: 21}}},
		}}, nil
	})
	return incoming
}

func runPropertySweep(t *testing.T, omitsPropertyReads bool) (graph.Store, int64) {
	t.Helper()
	t.Setenv(SweepEnv, "") // demand default
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "shapes.py"), []byte(propertySource), 0o644))
	server := newFakeLSPServer()
	incoming := tyLikePropertyServer(server, repoRoot)
	p, cleanup := providerWithFakeServer(t, server, []string{"python"})
	defer cleanup()
	p.spec = &ServerSpec{Name: "fake-lsp", Languages: []string{"python"}, Extensions: []string{".py"},
		OutgoingCallsOmitPropertyReads: omitsPropertyReads}
	g := propertyGraph()
	require.NoError(t, runEnrich(t, p, g, repoRoot, 3*time.Second))
	return g, incoming.Load()
}

func readEdge(g graph.Store) *graph.Edge {
	for _, e := range g.GetOutEdges("shapes.py::read_property") {
		if e.Kind == graph.EdgeCalls && e.To == "shapes.py::Item.value" {
			return e
		}
	}
	return nil
}

// A server whose outgoingCalls omits property reads gets incomingCalls on
// the getter, and the read lands as a call edge at the read's line, at the
// lsp_resolved tier an outgoing hop would have produced.
func TestLSP_Enrich_PropertyReadsFromIncomingCalls(t *testing.T) {
	g, incoming := runPropertySweep(t, true)
	assert.Equal(t, int64(1), incoming, "incomingCalls is asked for the getter only")
	e := readEdge(g)
	require.NotNil(t, e, "the property read must land as a call edge")
	assert.Equal(t, graph.OriginLSPResolved, e.Origin)
	assert.Equal(t, 10, e.Line, "anchored at the read, not the caller's declaration")
}

// Without the spec flag nothing changes: a plain getter is neither demand-
// nor dispatch-bearing, so its incoming side is not asked and the read stays
// missing (pyright reports it through outgoingCalls instead).
func TestLSP_Enrich_PropertyReadsNeedTheSpecFlag(t *testing.T) {
	g, incoming := runPropertySweep(t, false)
	assert.Zero(t, incoming)
	assert.Nil(t, readEdge(g))
}
