package rerank

import (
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
