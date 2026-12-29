package query

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestGetCallChain_RecordsDispatchBoundary: a forward call-chain walk that
// drops an unresolved (dynamic-dispatch) out-edge must flag the reachable set
// as a floor and name the boundary.
func TestGetCallChain_RecordsDispatchBoundary(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "A", Kind: graph.KindFunction, Name: "A"})
	g.AddNode(&graph.Node{ID: "B", Kind: graph.KindFunction, Name: "B"})
	g.AddEdge(&graph.Edge{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved})
	// B dispatches to an unresolved target the resolver could not bind.
	g.AddEdge(&graph.Edge{From: "B", To: "unresolved::handler", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred})

	sg := NewEngine(g).GetCallChain("A", QueryOptions{Depth: 3, Limit: 50})
	if !sg.LowerBound {
		t.Fatalf("expected LowerBound=true, got boundaries=%+v", sg.Boundaries)
	}
	if len(sg.Boundaries) != 1 {
		t.Fatalf("expected 1 boundary, got %d: %+v", len(sg.Boundaries), sg.Boundaries)
	}
	b := sg.Boundaries[0]
	if b.SeedID != "B" || b.Target != "handler" || b.Reason != graph.BoundaryDynamicDispatch || b.Direction != "callees" {
		t.Errorf("unexpected boundary: %+v", b)
	}
}

func deriveRefEdge(from, to, path string) *graph.Edge {
	return &graph.Edge{From: from, To: to, Kind: graph.EdgeReferences, Origin: graph.OriginASTResolved,
		Meta: map[string]any{"ref_context": "static_access", "via": "derive", "rust_type_path": path}}
}

// TestGetDependencies_IgnoresDeriveReferences: derive references dropped by
// a forward dependency walk are macro expansions in this crate, not
// dispatch sites — they must not flag the result as a lower bound, while a
// genuine unresolved call still does.
func TestGetDependencies_IgnoresDeriveReferences(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "S", Kind: graph.KindFunction, Name: "S"})
	g.AddEdge(deriveRefEdge("S", "unresolved::thiserror::Error", "thiserror::Error"))
	g.AddEdge(deriveRefEdge("S", "unresolved::Debug", "Debug"))
	g.AddEdge(&graph.Edge{From: "S", To: "unresolved::handler", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred})

	sg := NewEngine(g).GetDependencies("S", QueryOptions{Depth: 2, Limit: 50})
	if len(sg.Boundaries) != 1 || sg.Boundaries[0].Target != "handler" {
		t.Fatalf("expected only the genuine call boundary, got %+v", sg.Boundaries)
	}
	if !sg.LowerBound {
		t.Error("genuine unresolved call must still raise the lower bound")
	}

	only := graph.New()
	only.AddNode(&graph.Node{ID: "S", Kind: graph.KindFunction, Name: "S"})
	only.AddEdge(deriveRefEdge("S", "unresolved::thiserror::Error", "thiserror::Error"))
	only.AddEdge(deriveRefEdge("S", "unresolved::Debug", "Debug"))
	sg = NewEngine(only).GetDependencies("S", QueryOptions{Depth: 2, Limit: 50})
	if sg.LowerBound || len(sg.Boundaries) != 0 {
		t.Errorf("derive references alone must not flag a lower bound, got LowerBound=%v boundaries=%+v", sg.LowerBound, sg.Boundaries)
	}
}

// TestCalleeBoundariesFromAdjacency_IgnoresDeriveReferences pins the batched
// BFS reconstruction path directly.
func TestCalleeBoundariesFromAdjacency_IgnoresDeriveReferences(t *testing.T) {
	adj := map[string][]*graph.Edge{
		"S": {
			deriveRefEdge("S", "unresolved::thiserror::Error", "thiserror::Error"),
			{From: "S", To: "unresolved::handler", Kind: graph.EdgeCalls},
			{From: "S", To: "unresolved::Missing", Kind: graph.EdgeReferences},
		},
	}
	kindSet := map[graph.EdgeKind]bool{graph.EdgeCalls: true, graph.EdgeReferences: true}
	bs := calleeBoundariesFromAdjacency([]string{"S"}, adj, kindSet)
	if len(bs) != 2 {
		t.Fatalf("expected the 2 genuine boundaries, got %+v", bs)
	}
	for _, b := range bs {
		if b.Target == "thiserror::Error" {
			t.Errorf("derive reference reported as boundary: %+v", b)
		}
	}
}

// TestGetCallChain_NoBoundary: a fully-resolved chain reports no boundary and
// no lower-bound flag (so existing responses are unchanged).
func TestGetCallChain_NoBoundary(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "A", Kind: graph.KindFunction, Name: "A"})
	g.AddNode(&graph.Node{ID: "B", Kind: graph.KindFunction, Name: "B"})
	g.AddEdge(&graph.Edge{From: "A", To: "B", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved})
	sg := NewEngine(g).GetCallChain("A", QueryOptions{Depth: 3, Limit: 50})
	if sg.LowerBound || len(sg.Boundaries) != 0 {
		t.Errorf("expected no boundary, got LowerBound=%v boundaries=%+v", sg.LowerBound, sg.Boundaries)
	}
}
