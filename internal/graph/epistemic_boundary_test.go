package graph

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func boundaryGraph() *Graph {
	g := New()
	for _, id := range []string{"A", "B", "C"} {
		g.AddNode(&Node{ID: id, Kind: KindMethod, Name: id})
	}
	// A implements an interface method → caller-side dispatch boundary.
	g.AddEdge(&Edge{From: "A", To: "iface::I.M", Kind: EdgeImplements, Origin: OriginASTResolved})
	// B calls an unresolved (dynamic-dispatch) target → callee-side floor.
	g.AddEdge(&Edge{From: "B", To: "unresolved::handler", Kind: EdgeCalls, Origin: OriginASTInferred})
	// C calls a stdlib stub → listed but not floor-making.
	g.AddEdge(&Edge{From: "C", To: "stdlib::fmt.Println", Kind: EdgeCalls, Origin: OriginASTResolved})
	return g
}

func TestCalleeBoundaries(t *testing.T) {
	g := boundaryGraph()
	bs := CalleeBoundaries(g, []string{"B", "C"}, 0)
	if len(bs) != 2 {
		t.Fatalf("expected 2 callee boundaries, got %d: %+v", len(bs), bs)
	}
	byReason := map[BoundaryReason]EpistemicBoundary{}
	for _, b := range bs {
		byReason[b.Reason] = b
		if b.Direction != "callees" {
			t.Errorf("expected callees direction, got %s", b.Direction)
		}
	}
	if d, ok := byReason[BoundaryDynamicDispatch]; !ok || d.Target != "handler" {
		t.Errorf("expected dynamic_dispatch boundary on 'handler', got %+v", byReason)
	}
	if _, ok := byReason[BoundaryStub]; !ok {
		t.Errorf("expected stub boundary for stdlib call, got %+v", byReason)
	}
}

// Derive references (qualified and unqualified) are not dynamic dispatch:
// a forward walk drops them without uncertainty, while genuine unresolved
// calls/references remain boundaries.
func TestCalleeBoundariesIgnoresDeriveReferences(t *testing.T) {
	deriveRef := func(to, path string) *Edge {
		return &Edge{From: "S", To: to, Kind: EdgeReferences, Origin: OriginASTResolved,
			Meta: map[string]any{"ref_context": "static_access", "via": "derive", "rust_type_path": path}}
	}
	g := New()
	g.AddNode(&Node{ID: "S", Kind: KindType, Name: "S"})
	g.AddEdge(deriveRef("unresolved::thiserror::Error", "thiserror::Error"))
	g.AddEdge(deriveRef("unresolved::Debug", "Debug"))
	g.AddEdge(&Edge{From: "S", To: "unresolved::handler", Kind: EdgeCalls, Origin: OriginASTInferred})
	g.AddEdge(&Edge{From: "S", To: "unresolved::Missing", Kind: EdgeReferences, Meta: map[string]any{"ref_context": "static_access"}})

	bs := CalleeBoundaries(g, []string{"S"}, 0)
	if len(bs) != 2 {
		t.Fatalf("expected only the genuine call+reference boundaries, got %+v", bs)
	}
	for _, b := range bs {
		if b.Target == "thiserror::Error" || b.Target == "Debug" {
			t.Errorf("derive reference reported as dispatch boundary: %+v", b)
		}
		if b.Reason != BoundaryDynamicDispatch || b.Direction != "callees" {
			t.Errorf("unexpected boundary: %+v", b)
		}
	}
	if !LowerBoundCaveat(bs) {
		t.Error("genuine dispatch boundaries must still raise the floor")
	}

	only := New()
	only.AddNode(&Node{ID: "S", Kind: KindType, Name: "S"})
	only.AddEdge(deriveRef("unresolved::thiserror::Error", "thiserror::Error"))
	only.AddEdge(deriveRef("unresolved::Debug", "Debug"))
	if bs := CalleeBoundaries(only, []string{"S"}, 0); len(bs) != 0 || LowerBoundCaveat(bs) {
		t.Errorf("derive references alone must produce no boundary, got %+v", bs)
	}

	if reason, ok := ClassifyDroppedEdge(deriveRef("unresolved::thiserror::Error", "thiserror::Error")); ok {
		t.Errorf("ClassifyDroppedEdge(derive ref) = (%q, true), want not a boundary", reason)
	}
	if reason, ok := ClassifyDroppedEdge(&Edge{From: "S", To: "unresolved::handler", Kind: EdgeCalls}); !ok || reason != BoundaryDynamicDispatch {
		t.Errorf("ClassifyDroppedEdge(genuine call) = (%q, %v), want dynamic dispatch", reason, ok)
	}
}

func TestCallerBoundaries(t *testing.T) {
	g := boundaryGraph()
	bs := CallerBoundaries(g, []string{"A"}, 0)
	if len(bs) != 1 {
		t.Fatalf("expected 1 caller boundary, got %d: %+v", len(bs), bs)
	}
	b := bs[0]
	if b.Reason != BoundaryInterfaceDispatch || b.Direction != "callers" {
		t.Errorf("unexpected boundary: %+v", b)
	}
	// A method that implements nothing has no caller boundary.
	if got := CallerBoundaries(g, []string{"B"}, 0); len(got) != 0 {
		t.Errorf("expected no boundary for non-implementing node, got %+v", got)
	}
}

// deriveBoundaryGraph builds a seed with nDerives derive implements edges
// plus the given genuine dispatch edges.
func deriveBoundaryGraph(nDerives int, genuine ...*Edge) *Graph {
	g := New()
	g.AddNode(&Node{ID: "S", Kind: KindType, Name: "S"})
	for i := range nDerives {
		g.AddEdge(&Edge{
			From: "S", To: fmt.Sprintf("unresolved::Trait%03d", i), Kind: EdgeImplements,
			Origin: OriginASTInferred, Meta: map[string]any{"via": "derive"},
		})
	}
	for _, e := range genuine {
		g.AddEdge(e)
	}
	return g
}

// More derives than the boundary cap must not read as interface dispatch:
// they produce no boundary, raise no floor, and do not hide the genuine
// implements/overrides edges behind them.
func TestCallerBoundariesIgnoresDeriveImplements(t *testing.T) {
	g := deriveBoundaryGraph(maxBoundaries+10,
		&Edge{From: "S", To: "pkg::RealTrait", Kind: EdgeImplements, Origin: OriginASTInferred, Meta: map[string]any{"via": "impl"}},
		&Edge{From: "S", To: "pkg::RealTrait.run", Kind: EdgeOverrides, Origin: OriginASTResolved},
	)
	bs := CallerBoundaries(g, []string{"S"}, 0)
	if len(bs) != 2 {
		t.Fatalf("expected exactly the 2 genuine dispatch boundaries, got %+v", bs)
	}
	for _, b := range bs {
		if b.Reason != BoundaryInterfaceDispatch {
			t.Errorf("unexpected boundary: %+v", b)
		}
	}
	if !LowerBoundCaveat(bs) {
		t.Error("genuine dispatch boundaries must still raise the floor")
	}

	// Derives alone never raise the floor.
	only := deriveBoundaryGraph(maxBoundaries + 10)
	if bs := CallerBoundaries(only, []string{"S"}, 0); len(bs) != 0 || LowerBoundCaveat(bs) {
		t.Errorf("derives alone must produce no boundary, got %+v", bs)
	}
}

// At the cap, genuine edges still fill the list: derives interleaved ahead
// of them spend no output budget.
func TestCallerBoundariesGenuineEdgesCountAtCap(t *testing.T) {
	g := deriveBoundaryGraph(maxBoundaries + 10)
	for i := range maxBoundaries + 5 {
		g.AddEdge(&Edge{From: "S", To: fmt.Sprintf("pkg::Genuine%03d", i), Kind: EdgeImplements, Meta: map[string]any{"via": "impl"}})
	}
	bs, truncated := CallerBoundariesContext(context.Background(), g, []string{"S"}, 0)
	if len(bs) != maxBoundaries {
		t.Fatalf("expected the cap filled with genuine boundaries, got %d: %+v", len(bs), bs)
	}
	if !truncated {
		t.Error("more genuine edges than the cap must report truncation")
	}
	for _, b := range bs {
		if !strings.HasPrefix(b.Target, "pkg::Genuine") {
			t.Errorf("derive edge consumed boundary budget: %+v", b)
		}
	}
}

// The impact caller path shares the same exclusion (and the metadata
// projection that carries via=derive).
func TestImpactCallerBoundariesIgnoresDeriveImplements(t *testing.T) {
	g := deriveBoundaryGraph(maxBoundaries+10,
		&Edge{From: "S", To: "pkg::RealTrait", Kind: EdgeImplements, Meta: map[string]any{"via": "impl"}},
	)
	bs, truncated := ImpactCallerBoundariesContext(context.Background(), g, []string{"S"}, map[string]*Node{
		"S": {ID: "S", Name: "S"},
	})
	if truncated {
		t.Errorf("derives caused false truncation: %+v", bs)
	}
	if len(bs) != 1 || bs[0].Target != "pkg::RealTrait" {
		t.Fatalf("expected only the genuine boundary, got %+v", bs)
	}
}

func TestLowerBoundCaveat(t *testing.T) {
	cases := []struct {
		name string
		bs   []EpistemicBoundary
		want bool
	}{
		{"empty", nil, false},
		{"dynamic", []EpistemicBoundary{{Reason: BoundaryDynamicDispatch}}, true},
		{"interface", []EpistemicBoundary{{Reason: BoundaryInterfaceDispatch}}, true},
		{"stub only", []EpistemicBoundary{{Reason: BoundaryStub}}, false},
		{"external only", []EpistemicBoundary{{Reason: BoundaryExternal}}, false},
		{"mixed", []EpistemicBoundary{{Reason: BoundaryStub}, {Reason: BoundaryDynamicDispatch}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LowerBoundCaveat(tc.bs); got != tc.want {
				t.Errorf("LowerBoundCaveat = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClassifyDroppedTarget(t *testing.T) {
	cases := []struct {
		target string
		kind   EdgeKind
		reason BoundaryReason
		ok     bool
	}{
		{"unresolved::Foo", EdgeCalls, BoundaryDynamicDispatch, true},
		{"external::lodash.map", EdgeCalls, BoundaryExternal, true},
		{"stdlib::fmt.Println", EdgeCalls, BoundaryStub, true},
		{"pkg/x.go::Real", EdgeCalls, "", false},
	}
	for _, tc := range cases {
		reason, ok := ClassifyDroppedTarget(tc.target, tc.kind)
		if ok != tc.ok || reason != tc.reason {
			t.Errorf("ClassifyDroppedTarget(%q) = (%q,%v), want (%q,%v)", tc.target, reason, ok, tc.reason, tc.ok)
		}
	}
}
