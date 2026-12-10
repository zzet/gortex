package rerank

import (
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestApplyFileDiversity_DeclarationsStayAboveBindings pins that the
// bounded same-file demotion never moves a declaration below a parameter
// or local the scoring placed after it. Before, big.go's fourth field was
// demoted six places, past five bindings.
func TestApplyFileDiversity_DeclarationsStayAboveBindings(t *testing.T) {
	decl := func(id, fp string) *Candidate {
		return &Candidate{Node: &graph.Node{ID: id, Kind: graph.KindField, FilePath: fp}}
	}
	bind := func(id, fp string) *Candidate {
		return &Candidate{Node: &graph.Node{ID: id, Kind: graph.KindParam, FilePath: fp}}
	}
	cands := []*Candidate{
		decl("d1", "big.go"), decl("d2", "big.go"), decl("d3", "big.go"), decl("d4", "big.go"),
		bind("p1", "a.go"), bind("p2", "b.go"), bind("p3", "c.go"), bind("p4", "d.go"),
		bind("p5", "e.go"), bind("p6", "f.go"), bind("p7", "g.go"),
	}
	applyFileDiversity(cands)
	got := make([]string, len(cands))
	for i, c := range cands {
		got[i] = c.Node.ID
	}
	want := []string{"d1", "d2", "d3", "d4", "p1", "p2", "p3", "p4", "p5", "p6", "p7"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("applyFileDiversity = %v, want %v", got, want)
		}
	}

	// Within the declarations the bounded demotion still applies.
	cands = []*Candidate{
		decl("b1", "big.go"), decl("b2", "big.go"), decl("b3", "big.go"),
		decl("b4", "big.go"), decl("s1", "small.go"), bind("p1", "a.go"),
	}
	applyFileDiversity(cands)
	pos := map[string]int{}
	for i, c := range cands {
		pos[c.Node.ID] = i
	}
	if pos["s1"] >= pos["b4"] || pos["p1"] != len(cands)-1 {
		t.Fatalf("declaration run must still diversify with the binding last: %v", pos)
	}
}

// TestApplyFileDiversity_DemotedBindingHoldsOnlyItsOwnPlace pins that a
// demoted declaration is held above a later binding at the binding's
// demoted position, not its original one, so it still moves past the
// declarations ranked between them; and that a list of only bindings is
// demoted as before.
func TestApplyFileDiversity_DemotedBindingHoldsOnlyItsOwnPlace(t *testing.T) {
	mk := func(id, fp string, kind graph.NodeKind) *Candidate {
		return &Candidate{Node: &graph.Node{ID: id, Kind: kind, FilePath: fp}}
	}
	ids := func(cands []*Candidate) []string {
		out := make([]string, len(cands))
		for i, c := range cands {
			out[i] = c.Node.ID
		}
		return out
	}
	// d3 is demoted three places, the big.go local six: d3 passes e but
	// stays above the local.
	cands := []*Candidate{
		mk("d1", "big.go", graph.KindField), mk("d2", "big.go", graph.KindField),
		mk("d3", "big.go", graph.KindField), mk("p", "big.go", graph.KindLocal),
		mk("e", "e.go", graph.KindFunction), mk("f", "f.go", graph.KindFunction),
		mk("g", "g.go", graph.KindFunction),
	}
	applyFileDiversity(cands)
	if got, want := ids(cands), []string{"d1", "d2", "e", "d3", "f", "g", "p"}; !slices.Equal(got, want) {
		t.Fatalf("applyFileDiversity = %v, want %v", got, want)
	}

	cands = []*Candidate{
		mk("b1", "big.go", graph.KindParam), mk("b2", "big.go", graph.KindParam),
		mk("b3", "big.go", graph.KindParam), mk("b4", "big.go", graph.KindParam),
		mk("b5", "big.go", graph.KindParam), mk("s1", "small.go", graph.KindParam),
	}
	applyFileDiversity(cands)
	if got, want := ids(cands), []string{"b1", "b2", "b3", "s1", "b4", "b5"}; !slices.Equal(got, want) {
		t.Fatalf("all bindings: applyFileDiversity = %v, want %v", got, want)
	}
}
