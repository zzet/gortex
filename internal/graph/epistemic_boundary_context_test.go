package graph

import (
	"context"
	"fmt"
	"testing"
)

type boundaryContextStoreStub struct {
	Store
	edges        map[string][]*Edge
	nodes        map[string]*Node
	edgeErr      error
	nodeErr      error
	edgeCalled   bool
	nodeCalled   bool
	legacyCalled bool
}

func (s *boundaryContextStoreStub) GetOutEdgesByNodeIDsContext(context.Context, []string, int) (map[string][]*Edge, bool, error) {
	s.edgeCalled = true
	return s.edges, false, s.edgeErr
}

func (s *boundaryContextStoreStub) GetNodesByIDsContext(context.Context, []string) (map[string]*Node, error) {
	s.nodeCalled = true
	return s.nodes, s.nodeErr
}

func (s *boundaryContextStoreStub) GetOutEdges(string) []*Edge {
	s.legacyCalled = true
	return nil
}

func (s *boundaryContextStoreStub) GetNodesByIDs([]string) map[string]*Node {
	s.legacyCalled = true
	return nil
}

// A reader without the bounded impact read keeps the legacy batch path
// (and its existing fetch budget); the named filter still excludes
// derive implements edges from the reported boundaries.
func TestCallerBoundariesContextFallbackFiltersDerives(t *testing.T) {
	edges := map[string][]*Edge{
		"seed": {
			{From: "seed", To: "unresolved::Debug", Kind: EdgeImplements, Meta: map[string]any{"via": "derive"}},
			{From: "seed", To: "unresolved::Clone", Kind: EdgeImplements, Meta: map[string]any{"via": "derive"}},
			{From: "seed", To: "pkg::Trait.run", Kind: EdgeOverrides},
			{From: "seed", To: "pkg::Trait", Kind: EdgeImplements, Meta: map[string]any{"via": "impl"}},
		},
	}
	s := &boundaryContextStoreStub{
		edges: edges,
		nodes: map[string]*Node{"seed": {ID: "seed", Name: "Run"}},
	}

	boundaries, truncated := CallerBoundariesContext(context.Background(), s, []string{"seed"}, 0)
	if truncated {
		t.Fatal("unexpected truncated result")
	}
	if len(boundaries) != 2 {
		t.Fatalf("boundaries = %#v, want only the genuine implements + overrides", boundaries)
	}
	for _, b := range boundaries {
		if b.Target == "Debug" || b.Target == "Clone" {
			t.Fatalf("derive edge reported as dispatch boundary: %#v", boundaries)
		}
	}
}

// calleeFallbackStub is a BoundaryReader without the bounded impact read:
// the forward scan falls back to per-node GetOutEdges.
type calleeFallbackStub struct {
	edges map[string][]*Edge
	nodes map[string]*Node
}

func (s *calleeFallbackStub) GetOutEdges(id string) []*Edge { return s.edges[id] }
func (s *calleeFallbackStub) GetNodesByIDs(ids []string) map[string]*Node {
	out := make(map[string]*Node, len(ids))
	for _, id := range ids {
		if n := s.nodes[id]; n != nil {
			out[id] = n
		}
	}
	return out
}

func TestCalleeBoundariesContextFallbackFiltersDerives(t *testing.T) {
	s := &calleeFallbackStub{
		edges: map[string][]*Edge{
			"seed": {
				{From: "seed", To: "unresolved::thiserror::Error", Kind: EdgeReferences, Meta: map[string]any{"via": "derive", "rust_type_path": "thiserror::Error"}},
				{From: "seed", To: "unresolved::Debug", Kind: EdgeReferences, Meta: map[string]any{"via": "derive", "rust_type_path": "Debug"}},
				{From: "seed", To: "unresolved::handler", Kind: EdgeCalls},
			},
		},
		nodes: map[string]*Node{"seed": {ID: "seed", Name: "S"}},
	}
	boundaries, truncated := CalleeBoundariesContext(context.Background(), s, []string{"seed"}, 0)
	if truncated {
		t.Fatal("unexpected truncated result")
	}
	if len(boundaries) != 1 || boundaries[0].Target != "handler" || boundaries[0].SeedName != "S" {
		t.Fatalf("boundaries = %#v, want only the genuine call", boundaries)
	}
}

// Through the bounded impact read, derive rows are compacted before
// admission: more derives than the cap neither truncate nor hide the
// genuine boundary behind them.
func TestCalleeBoundariesContextDerivesDoNotSpendCap(t *testing.T) {
	g := New()
	g.AddNode(&Node{ID: "S", Kind: KindType, Name: "S"})
	for i := range maxBoundaries + 10 {
		g.AddEdge(&Edge{From: "S", To: fmt.Sprintf("unresolved::Trait%03d", i), Kind: EdgeReferences,
			Meta: map[string]any{"via": "derive", "rust_type_path": fmt.Sprintf("Trait%03d", i)}})
	}
	g.AddEdge(&Edge{From: "S", To: "unresolved::handler", Kind: EdgeCalls})

	boundaries, truncated := CalleeBoundariesContext(context.Background(), g, []string{"S"}, 0)
	if truncated {
		t.Fatalf("derives caused false truncation: %+v", boundaries)
	}
	if len(boundaries) != 1 || boundaries[0].Target != "handler" {
		t.Fatalf("boundaries = %#v, want only the genuine call", boundaries)
	}
}

// Regression: with limit 1, a resolved call ahead of the unresolved
// boundary must not spend the only admission slot — every non-boundary
// row (resolved targets and derives alike) is compacted before the
// limit, on both the impact-read and fallback paths.
func TestCalleeBoundariesLimitOneResolvedCallDoesNotHideBoundary(t *testing.T) {
	build := func(g *Graph) {
		g.AddNode(&Node{ID: "S", Kind: KindFunction, Name: "S"})
		g.AddNode(&Node{ID: "real::Real", Kind: KindFunction, Name: "Real"})
		g.AddEdge(&Edge{From: "S", To: "real::Real", Kind: EdgeCalls})
		g.AddEdge(&Edge{From: "S", To: "unresolved::thiserror::Error", Kind: EdgeReferences,
			Meta: map[string]any{"via": "derive", "rust_type_path": "thiserror::Error"}})
		g.AddEdge(&Edge{From: "S", To: "unresolved::handler", Kind: EdgeCalls})
	}

	g := New()
	build(g)
	boundaries, truncated := CalleeBoundariesContext(context.Background(), g, []string{"S"}, 1)
	if truncated {
		t.Fatalf("resolved/derive rows caused false truncation: %+v", boundaries)
	}
	if len(boundaries) != 1 || boundaries[0].Target != "handler" {
		t.Fatalf("boundaries = %#v, want only the unresolved handler at limit 1", boundaries)
	}
	if bs := CalleeBoundaries(g, []string{"S"}, 1); len(bs) != 1 || bs[0].Target != "handler" {
		t.Fatalf("ordinary CalleeBoundaries = %#v, want only handler", bs)
	}

	stub := &calleeFallbackStub{
		edges: map[string][]*Edge{
			"S": {
				{From: "S", To: "real::Real", Kind: EdgeCalls},
				{From: "S", To: "unresolved::thiserror::Error", Kind: EdgeReferences, Meta: map[string]any{"via": "derive", "rust_type_path": "thiserror::Error"}},
				{From: "S", To: "unresolved::handler", Kind: EdgeCalls},
			},
		},
		nodes: map[string]*Node{"S": {ID: "S", Name: "S"}},
	}
	boundaries, truncated = CalleeBoundariesContext(context.Background(), stub, []string{"S"}, 1)
	if truncated || len(boundaries) != 1 || boundaries[0].Target != "handler" {
		t.Fatalf("fallback boundaries = %#v (truncated=%v), want only handler", boundaries, truncated)
	}
}

// Caller-side twin of the limit-1 regression: derive implements ahead of
// the genuine one spend no admission slot.
func TestCallerBoundariesLimitOneDeriveDoesNotHideGenuine(t *testing.T) {
	g := New()
	g.AddNode(&Node{ID: "S", Kind: KindType, Name: "S"})
	for i := range 3 {
		g.AddEdge(&Edge{From: "S", To: fmt.Sprintf("unresolved::Trait%03d", i), Kind: EdgeImplements,
			Meta: map[string]any{"via": "derive"}})
	}
	g.AddEdge(&Edge{From: "S", To: "pkg::Trait", Kind: EdgeImplements, Meta: map[string]any{"via": "impl"}})

	boundaries, truncated := CallerBoundariesContext(context.Background(), g, []string{"S"}, 1)
	if truncated {
		t.Fatalf("derives caused false truncation: %+v", boundaries)
	}
	if len(boundaries) != 1 || boundaries[0].Target != "pkg::Trait" {
		t.Fatalf("boundaries = %#v, want only the genuine implements at limit 1", boundaries)
	}
}

func TestCalleeBoundariesContextStopsBeforeStoreReadsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	boundaries, truncated := CalleeBoundariesContext(ctx, New(), []string{"seed"}, 0)
	if len(boundaries) != 0 || !truncated {
		t.Fatalf("CalleeBoundariesContext = (%v, %v), want empty conservative result", boundaries, truncated)
	}
}

func TestCallerBoundariesContextStopsBeforeStoreReadsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &boundaryContextStoreStub{}

	boundaries, truncated := CallerBoundariesContext(ctx, s, []string{"seed"}, 1)
	if len(boundaries) != 0 || !truncated {
		t.Fatalf("CallerBoundariesContext = (%v, %v), want empty conservative result", boundaries, truncated)
	}
	if s.edgeCalled || s.nodeCalled || s.legacyCalled {
		t.Fatal("store read attempted after cancellation")
	}
}

func TestCallerBoundariesContextUsesCancellableBatchReads(t *testing.T) {
	s := &boundaryContextStoreStub{
		edges: map[string][]*Edge{
			"seed": {{From: "seed", To: "pkg::Trait.method", Kind: EdgeImplements}},
		},
		nodes: map[string]*Node{
			"seed": {ID: "seed", Name: "Run"},
		},
	}

	boundaries, truncated := CallerBoundariesContext(context.Background(), s, []string{"seed"}, 1)
	if truncated {
		t.Fatal("unexpected truncated result")
	}
	if len(boundaries) != 1 || boundaries[0].SeedName != "Run" {
		t.Fatalf("boundaries = %#v, want one boundary named Run", boundaries)
	}
	if !s.edgeCalled || !s.nodeCalled {
		t.Fatal("cancellable batch methods were not both used")
	}
	if s.legacyCalled {
		t.Fatal("legacy store read used despite context-aware methods")
	}
}
