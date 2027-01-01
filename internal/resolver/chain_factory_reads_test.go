package resolver

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// factoryChainReadStore counts the name and incoming-edge reads of a run.
type factoryChainReadStore struct {
	graph.Store
	names, incoming map[string]int
}

func (s *factoryChainReadStore) FindNodesByName(name string) []*graph.Node {
	s.names[name]++
	return s.Store.FindNodesByName(name)
}

func (s *factoryChainReadStore) GetInEdges(id string) []*graph.Edge {
	s.incoming[id]++
	return s.Store.GetInEdges(id)
}

// factoryChainMixGraph has chains that share names but end differently.
func factoryChainMixGraph(g graph.Store) {
	typ := func(id, name string, kind graph.NodeKind) {
		g.AddNode(&graph.Node{ID: id, Kind: kind, Name: name, FilePath: "types.go"})
	}
	typ("types.go::Builder", "Builder", graph.KindType)
	typ("types.go::Widget", "Widget", graph.KindType)
	typ("types.go::Shape", "Shape", graph.KindInterface)
	typ("types.go::Circle", "Circle", graph.KindType)
	typ("types.go::Square", "Square", graph.KindType)

	g.AddNode(fn("new.go::New", "New", "new.go", "Builder"))
	g.AddNode(fn("new.go::draw", "draw", "new.go", "Shape"))
	g.AddNode(fn("new.go::pick", "pick", "new.go", "Builder"))
	g.AddNode(fn("old.go::pick", "pick", "old.go", "Widget"))
	g.AddNode(method("b.go::Builder.Build", "Build", "b.go", "Builder", "Widget"))
	g.AddNode(method("w.go::Widget.Run", "Run", "w.go", "Widget", ""))
	g.AddNode(method("c.go::Circle.Run", "Run", "c.go", "Circle", ""))
	g.AddNode(method("s.go::Square.Run", "Run", "s.go", "Square", ""))
	g.AddNode(method("c.go::Circle.Radius", "Radius", "c.go", "Circle", "Widget"))
	// A function that records a receiver types a chain, but is no target.
	helper := fn("b.go::Builder.Helper", "Helper", "b.go", "Widget")
	helper.Meta["receiver"] = "Builder"
	g.AddNode(helper)
	// Declared twice on the type: neither is the target.
	g.AddNode(method("w1.go::Widget.Twice", "Twice", "w1.go", "Widget", ""))
	g.AddNode(method("w2.go::Widget.Twice", "Twice", "w2.go", "Widget", ""))
	// Only a type that extends Widget declares Grow.
	typ("types.go::Panel", "Panel", graph.KindType)
	g.AddNode(method("p.go::Panel.Grow", "Grow", "p.go", "Panel", ""))

	for _, from := range []string{"types.go::Circle", "types.go::Square"} {
		g.AddEdge(&graph.Edge{From: from, To: "types.go::Shape", Kind: graph.EdgeImplements, FilePath: "types.go"})
	}
	g.AddEdge(&graph.Edge{From: "types.go::Panel", To: "types.go::Widget", Kind: graph.EdgeExtends, FilePath: "types.go"})
	g.AddNode(fn("main.go::main", "main", "main.go", ""))
	// A use of the type is no subtype.
	g.AddEdge(&graph.Edge{From: "main.go::main", To: "types.go::Widget", Kind: graph.EdgeReferences, FilePath: "main.go", Line: 1})
}

// Chains that share names end where each would alone, on both backends, and the
// run reads each name and each type's incoming edges once however many chains
// ask.
func TestResolveFactoryChainsReadsEachNameOnce(t *testing.T) {
	chains := []struct {
		expr, member, want string
		conformance        bool
	}{
		{expr: "New().Build()", member: "Run", want: "w.go::Widget.Run"},
		{expr: "New().Build(x, y)", member: "Run", want: "w.go::Widget.Run"},
		{expr: "Builder::Build()", member: "Run", want: "w.go::Widget.Run"},
		{expr: "New().Helper()", member: "Run", want: "w.go::Widget.Run"},
		{expr: "New()", member: "Helper"},
		{expr: "New()", member: "Run"},
		{expr: "New().Build()", member: "Twice"},
		{expr: "New().Build()", member: "Grow", want: "p.go::Panel.Grow", conformance: true},
		{expr: "draw()", member: "Run"},
		{expr: "draw()", member: "Radius", want: "c.go::Circle.Radius", conformance: true},
		{expr: "draw().Radius()", member: "Run", want: "w.go::Widget.Run"},
		{expr: "pick().Build()", member: "Run"},
		{expr: "Missing()", member: "Run"},
	}
	const repeats = 5
	backends := map[string]func(*testing.T) graph.Store{
		"memory": func(*testing.T) graph.Store { return graph.New() },
		"sqlite": func(t *testing.T) graph.Store {
			s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			return s
		},
	}
	for name, open := range backends {
		t.Run(name, func(t *testing.T) {
			g := open(t)
			factoryChainMixGraph(g)
			wantResolved := 0
			for i, chain := range chains {
				if chain.want != "" {
					wantResolved += repeats
				}
				for r := range repeats {
					g.AddEdge(&graph.Edge{
						From: "main.go::main", To: "unresolved::*." + chain.member, Kind: graph.EdgeCalls,
						FilePath: "main.go", Line: 10 + i*repeats + r, Meta: map[string]any{"receiver_expr": chain.expr},
					})
				}
			}

			counting := &factoryChainReadStore{Store: g, names: map[string]int{}, incoming: map[string]int{}}
			assert.Equal(t, wantResolved, ResolveFactoryChains(counting))

			for name, reads := range counting.names {
				assert.Equal(t, 1, reads, "reads of the name %q", name)
			}
			assert.Contains(t, counting.names, "Run")
			for id, reads := range counting.incoming {
				assert.Equal(t, 1, reads, "reads of the edges into %s", id)
			}
			assert.Contains(t, counting.incoming, "types.go::Shape")

			byLine := map[int]*graph.Edge{}
			for _, e := range g.GetOutEdges("main.go::main") {
				if e.Kind == graph.EdgeCalls {
					byLine[e.Line] = e
				}
			}
			for i, chain := range chains {
				for r := range repeats {
					what := fmt.Sprintf("%s.%s, call %d", chain.expr, chain.member, r)
					e := byLine[10+i*repeats+r]
					require.NotNil(t, e, what)
					if chain.want == "" {
						assert.True(t, graph.IsUnresolvedTarget(e.To), "%s went to %s", what, e.To)
						continue
					}
					assert.Equal(t, chain.want, e.To, what)
					walked, _ := e.Meta["conformance_walked"].(bool)
					assert.Equal(t, chain.conformance, walked, what)
				}
			}
		})
	}
}
