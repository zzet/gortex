package scip

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// TestEnrichFromIndexRecordsTheCallBesideItsCompanionEdge pins what the import
// does at an awaited call the extractor could not bind.
//
// For `await x.Stop()` the extractor emits two edges from the caller: a
// "calls" edge and a "spawns" companion. When the receiver's type is unknown
// to it, the "calls" edge stays an unresolved placeholder while the companion
// may already point at the right method. The index then says, with compiler
// authority, that the caller references that method. Confirming the companion
// is right, but it is not enough: callers are read from "calls" edges, so the
// call itself has to be recorded too, or the one fact the index was brought in
// to supply never reaches a who-calls answer.
func TestEnrichFromIndexRecordsTheCallBesideItsCompanionEdge(t *testing.T) {
	p := NewProvider("scip-dotnet", nil, []string{"csharp"}, 120, zap.NewNop())

	const (
		caller = "Manager.cs::Manager.StopAll"
		target = "IDevice.cs::IDevice.Stop"
	)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: caller, Kind: graph.KindMethod, Name: "StopAll", FilePath: "Manager.cs", StartLine: 1, EndLine: 10, Language: "csharp"},
		{ID: target, Kind: graph.KindMethod, Name: "Stop", FilePath: "IDevice.cs", StartLine: 3, EndLine: 3, Language: "csharp"},
	}, []*graph.Edge{
		{From: caller, To: target, Kind: graph.EdgeSpawns, FilePath: "Manager.cs", Line: 5, Confidence: 0.7, ConfidenceLabel: "INFERRED"},
		{From: caller, To: "unresolved::*.Stop", Kind: graph.EdgeCalls, FilePath: "Manager.cs", Line: 5},
	})

	const (
		callerSymbol = "scip-dotnet nuget . . Manager#StopAll()."
		targetSymbol = "scip-dotnet nuget . . IDevice#Stop()."
	)
	index := &SCIPIndex{Documents: []SCIPDocument{
		{RelativePath: "IDevice.cs", Occurrences: []SCIPOccurrence{
			{Range: []int32{2, 9, 2, 13}, Symbol: targetSymbol, SymbolRoles: 1},
		}},
		{RelativePath: "Manager.cs", Occurrences: []SCIPOccurrence{
			{Range: []int32{0, 22, 0, 29}, Symbol: callerSymbol, SymbolRoles: 1},
			{Range: []int32{4, 26, 4, 30}, Symbol: targetSymbol},
		}},
	}}

	p.enrichFromIndexScoped(g, index, "", "/tmp/repo")

	var call, companion *graph.Edge
	for _, e := range g.GetOutEdges(caller) {
		if e.To != target {
			continue
		}
		switch e.Kind {
		case graph.EdgeCalls:
			call = e
		case graph.EdgeSpawns:
			companion = e
		}
	}
	require.NotNil(t, call, "the call must be recorded as a calls edge, not only on its spawns companion")
	assert.Equal(t, 1.0, call.Confidence)
	assert.Equal(t, 5, call.Line)
	require.NotNil(t, companion)
	assert.Equal(t, 1.0, companion.Confidence, "the companion the index vouches for is still confirmed")
}

// TestEnrichFromIndexAddsNoCallBesideACallbackReference: a function passed as
// a callback already has a "references" edge from the site that passes it.
// The index's reference there is a reference, not an invocation, so the
// import confirms that edge and records no call — and a "spawns" companion at
// another line does not license a call at this one either.
func TestEnrichFromIndexAddsNoCallBesideACallbackReference(t *testing.T) {
	p := NewProvider("scip-dotnet", nil, []string{"csharp"}, 120, zap.NewNop())

	const (
		caller = "Manager.cs::Manager.Wire"
		target = "Handlers.cs::Handlers.OnStop"
	)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: caller, Kind: graph.KindMethod, Name: "Wire", FilePath: "Manager.cs", StartLine: 1, EndLine: 10, Language: "csharp"},
		{ID: target, Kind: graph.KindMethod, Name: "OnStop", FilePath: "Handlers.cs", StartLine: 3, EndLine: 3, Language: "csharp"},
	}, []*graph.Edge{
		// bus.Subscribe(Handlers.OnStop) on line 5; an awaited call elsewhere on line 8.
		{From: caller, To: target, Kind: graph.EdgeReferences, FilePath: "Manager.cs", Line: 5, Confidence: 0.7, ConfidenceLabel: "INFERRED"},
		{From: caller, To: target, Kind: graph.EdgeSpawns, FilePath: "Manager.cs", Line: 8, Confidence: 0.7, ConfidenceLabel: "INFERRED"},
	})

	const (
		callerSymbol = "scip-dotnet nuget . . Manager#Wire()."
		targetSymbol = "scip-dotnet nuget . . Handlers#OnStop()."
	)
	index := &SCIPIndex{Documents: []SCIPDocument{
		{RelativePath: "Handlers.cs", Occurrences: []SCIPOccurrence{
			{Range: []int32{2, 9, 2, 15}, Symbol: targetSymbol, SymbolRoles: 1},
		}},
		{RelativePath: "Manager.cs", Occurrences: []SCIPOccurrence{
			{Range: []int32{0, 16, 0, 20}, Symbol: callerSymbol, SymbolRoles: 1},
			{Range: []int32{4, 22, 4, 28}, Symbol: targetSymbol}, // the callback, line 5
		}},
	}}

	p.enrichFromIndexScoped(g, index, "", "/tmp/repo")

	for _, e := range g.GetOutEdges(caller) {
		if e.To == target && e.Kind == graph.EdgeCalls {
			t.Fatalf("a callback reference became a call: %+v", e)
		}
	}
}
