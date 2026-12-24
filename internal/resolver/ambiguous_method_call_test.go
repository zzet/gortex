package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

func TestResolveMethodCall_AmbiguousCandidatesPreserveEvidence(t *testing.T) {
	g := graph.New()
	file := "pkg/prov.go"
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: "prov.go", FilePath: file, Language: "go"})

	var methodIDs []string
	for _, typ := range []string{"ScriptedDomainProvider", "ScriptedEmailProvider", "ScriptedDNSProvider"} {
		typeID := file + "::" + typ
		g.AddNode(&graph.Node{ID: typeID, Kind: graph.KindType, Name: typ, FilePath: file, Language: "go"})
		g.AddEdge(&graph.Edge{From: file, To: typeID, Kind: graph.EdgeDefines, FilePath: file})

		methodID := file + "::" + typ + ".recordSubmit"
		g.AddNode(&graph.Node{
			ID: methodID, Kind: graph.KindMethod, Name: "recordSubmit",
			FilePath: file, StartLine: 10, EndLine: 12, Language: "go",
			Meta: map[string]any{"receiver": typ},
		})
		g.AddEdge(&graph.Edge{From: file, To: methodID, Kind: graph.EdgeDefines, FilePath: file})
		g.AddEdge(&graph.Edge{From: methodID, To: typeID, Kind: graph.EdgeMemberOf, FilePath: file})
		methodIDs = append(methodIDs, methodID)
	}

	callerID := file + "::scriptedSubmission.submit"
	g.AddNode(&graph.Node{
		ID: callerID, Kind: graph.KindMethod, Name: "submit",
		FilePath: file, StartLine: 30, EndLine: 34, Language: "go",
		Meta: map[string]any{"receiver": "scriptedSubmission"},
	})
	g.AddEdge(&graph.Edge{From: file, To: callerID, Kind: graph.EdgeDefines, FilePath: file})

	const placeholderID = "unresolved::*.recordSubmit"
	callEdge := &graph.Edge{
		From: callerID, To: placeholderID,
		Kind: graph.EdgeCalls, FilePath: file, Line: 32,
	}
	g.AddEdge(callEdge)

	stats := New(g).ResolveAll()

	assert.Equal(t, 0, stats.Resolved)
	assert.Equal(t, 1, stats.Unresolved)
	assert.Equal(t, placeholderID, callEdge.To)
	assert.Empty(t, callEdge.Origin)
	assert.Nil(t, callEdge.Meta["dispatch"])
	assert.Len(t, g.GetInEdges(placeholderID), 1)

	for _, methodID := range methodIDs {
		for _, edge := range g.GetInEdges(methodID) {
			assert.NotEqual(t, graph.EdgeCalls, edge.Kind, "ambiguous call must not pick %s", methodID)
		}
		assert.Equal(t, graph.ZeroEdgeCoverageIncomplete, graph.ClassifyZeroEdge(g, methodID))
	}
}

func TestResolveMethodCall_AmbiguousMethodsWithFunctionStayUnresolved(t *testing.T) {
	g := graph.New()
	file := "pkg/call.go"
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: "call.go", FilePath: file, Language: "go"})
	g.AddNode(&graph.Node{ID: file + "::caller", Kind: graph.KindFunction, Name: "caller", FilePath: file, Language: "go"})

	for _, typ := range []string{"First", "Second"} {
		g.AddNode(&graph.Node{
			ID: file + "::" + typ + ".run", Kind: graph.KindMethod, Name: "run",
			FilePath: file, Language: "go", Meta: map[string]any{"receiver": typ},
		})
	}
	g.AddNode(&graph.Node{ID: file + "::run", Kind: graph.KindFunction, Name: "run", FilePath: file, Language: "go"})

	const placeholderID = "unresolved::*.run"
	callEdge := &graph.Edge{
		From: file + "::caller", To: placeholderID,
		Kind: graph.EdgeCalls, FilePath: file, Line: 10,
	}
	g.AddEdge(callEdge)

	stats := New(g).ResolveAll()

	assert.Equal(t, 0, stats.Resolved)
	assert.Equal(t, 1, stats.Unresolved)
	assert.Equal(t, placeholderID, callEdge.To,
		"a same-named function is not receiver evidence for choosing either method")
}

// A receiver type settles an ambiguous name only when it declares the method
// or is an interface the candidates may implement (#2902).
func TestResolveMethodCall_AmbiguousNameNeedsReceiverEvidence(t *testing.T) {
	const placeholderID = "unresolved::*.load"
	tests := []struct {
		name, receiver, want string
		owners               []string
	}{
		{"library type", "Properties", placeholderID, []string{"DateStore", "PriceStore"}},
		{"class that inherits the method", "Child", placeholderID, []string{"Archive", "Parent"}},
		{"interface", "Store", "shop/Archive.java::Archive.load", []string{"Archive", "Parent"}},
		{"single method", "Properties", "shop/Archive.java::Archive.load", []string{"Archive"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := graph.New()
			add := func(n *graph.Node) {
				n.Language = "java"
				g.AddNode(n)
			}
			caller := "shop/Settings.java"
			add(&graph.Node{ID: caller, Kind: graph.KindFile, Name: "Settings.java", FilePath: caller})
			add(&graph.Node{ID: caller + "::Settings.read", Kind: graph.KindMethod, Name: "read", FilePath: caller, Meta: map[string]any{"receiver": "Settings"}})
			add(&graph.Node{ID: "shop/Child.java::Child", Kind: graph.KindType, Name: "Child", FilePath: "shop/Child.java"})
			add(&graph.Node{ID: "shop/Store.java::Store", Kind: graph.KindInterface, Name: "Store", FilePath: "shop/Store.java"})
			for _, owner := range tt.owners {
				file := "shop/" + owner + ".java"
				add(&graph.Node{ID: file, Kind: graph.KindFile, Name: owner + ".java", FilePath: file})
				add(&graph.Node{ID: file + "::" + owner + ".load", Kind: graph.KindMethod, Name: "load", FilePath: file, Meta: map[string]any{"receiver": owner}})
			}
			call := &graph.Edge{
				From: caller + "::Settings.read", To: placeholderID, Kind: graph.EdgeCalls, FilePath: caller, Line: 5,
				Meta: map[string]any{"receiver_type": tt.receiver},
			}
			g.AddEdge(call)

			New(g).ResolveAll()

			assert.Equal(t, tt.want, call.To)
		})
	}
}

// Overloads in another directory leave the exact-type passes undecided, but the
// type does declare the method.
func TestResolveMethodCall_OverloadsOnReceiverTypeStillBind(t *testing.T) {
	g := graph.New()
	caller, owner := "app/Main.java", "lib/Queries.java"
	for _, f := range []string{caller, owner} {
		g.AddNode(&graph.Node{ID: f, Kind: graph.KindFile, Name: f, FilePath: f, Language: "java"})
	}
	g.AddNode(&graph.Node{ID: caller + "::Main.run", Kind: graph.KindMethod, Name: "run", FilePath: caller, Language: "java", Meta: map[string]any{"receiver": "Main"}})
	g.AddEdge(&graph.Edge{From: caller, To: owner, Kind: graph.EdgeImports, FilePath: caller})
	for _, id := range []string{"Queries.find", "Queries.find_L9"} {
		g.AddNode(&graph.Node{ID: owner + "::" + id, Kind: graph.KindMethod, Name: "find", FilePath: owner, Language: "java", Meta: map[string]any{"receiver": "Queries"}})
	}
	call := &graph.Edge{
		From: caller + "::Main.run", To: "unresolved::*.find", Kind: graph.EdgeCalls, FilePath: caller, Line: 5,
		Meta: map[string]any{"receiver_type": "Queries"},
	}
	g.AddEdge(call)

	New(g).ResolveAll()

	assert.Contains(t, call.To, owner+"::Queries.find")
}
