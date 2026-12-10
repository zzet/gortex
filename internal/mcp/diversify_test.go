package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search/rerank"
)

func divNode(id, file string) *graph.Node {
	return &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: file}
}

func divIDs(nodes []*graph.Node) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.ID
	}
	return out
}

func TestDiversifyByFile_DemotesOverCapHits(t *testing.T) {
	nodes := []*graph.Node{
		divNode("a1", "a.go"),
		divNode("a2", "a.go"),
		divNode("a3", "a.go"),
		divNode("a4", "a.go"),
		divNode("b1", "b.go"),
	}
	got, _ := diversifyByFile(nodes, nil, 2)
	// First 2 from a.go keep their slots, b1 stays, a3/a4 demoted.
	want := []string{"a1", "a2", "b1", "a3", "a4"}
	if ids := divIDs(got); !equalStrings(ids, want) {
		t.Errorf("diversifyByFile = %v, want %v", ids, want)
	}
}

func TestDiversifyByFile_DisabledWhenCapZero(t *testing.T) {
	nodes := []*graph.Node{divNode("a1", "a.go"), divNode("a2", "a.go")}
	got, _ := diversifyByFile(nodes, nil, 0)
	if ids := divIDs(got); !equalStrings(ids, []string{"a1", "a2"}) {
		t.Errorf("cap 0 must disable diversification, got %v", ids)
	}
}

func TestDiversifyByFile_NoOpWhenUnderCap(t *testing.T) {
	nodes := []*graph.Node{
		divNode("a1", "a.go"),
		divNode("b1", "b.go"),
		divNode("c1", "c.go"),
	}
	got, _ := diversifyByFile(nodes, nil, 3)
	if ids := divIDs(got); !equalStrings(ids, []string{"a1", "b1", "c1"}) {
		t.Errorf("no file over cap → order unchanged, got %v", ids)
	}
}

func TestDiversifyByFile_EmptyFilePathStaysInHead(t *testing.T) {
	nodes := []*graph.Node{
		divNode("a1", "a.go"),
		divNode("a2", "a.go"),
		divNode("nofile", ""),
		divNode("a3", "a.go"),
	}
	got, _ := diversifyByFile(nodes, nil, 1)
	// a.go capped at 1: a2/a3 demoted; the file-less node stays put.
	want := []string{"a1", "nofile", "a2", "a3"}
	if ids := divIDs(got); !equalStrings(ids, want) {
		t.Errorf("diversifyByFile = %v, want %v", ids, want)
	}
}

func TestDiversifyByFile_BreakdownStaysAligned(t *testing.T) {
	nodes := []*graph.Node{
		divNode("a1", "a.go"),
		divNode("a2", "a.go"),
		divNode("a3", "a.go"),
		divNode("b1", "b.go"),
	}
	breakdown := make([]*rerank.Candidate, len(nodes))
	for i, n := range nodes {
		breakdown[i] = &rerank.Candidate{Node: n, TextRank: i}
	}
	gotNodes, gotBreakdown := diversifyByFile(nodes, breakdown, 2)
	if len(gotBreakdown) != len(gotNodes) {
		t.Fatalf("breakdown length %d != nodes length %d", len(gotBreakdown), len(gotNodes))
	}
	for i := range gotNodes {
		if gotBreakdown[i].Node != gotNodes[i] {
			t.Errorf("breakdown[%d] node %q misaligned with result %q",
				i, gotBreakdown[i].Node.ID, gotNodes[i].ID)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestDiversifyByFile_DeclarationsStayAboveBindings pins that a file's
// capped declarations are demoted below the other declarations but not
// below the parameters and locals the rerank placed after them. Before,
// a fourth Config* declaration in config.go fell below every `config`
// binding in the result set.
func TestDiversifyByFile_DeclarationsStayAboveBindings(t *testing.T) {
	binding := func(id, file string, kind graph.NodeKind) *graph.Node {
		return &graph.Node{ID: id, Name: "config", Kind: kind, FilePath: file}
	}
	nodes := []*graph.Node{
		divNode("Config", "config.go"),
		divNode("LoadConfig", "config.go"),
		divNode("ConfigPath", "config.go"),
		divNode("ConfigDir", "config.go"),
		divNode("parseConfig", "parse.go"),
		binding("a.go::A#param:config", "a.go", graph.KindParam),
		binding("b.go::B#local:config@+1", "b.go", graph.KindLocal),
		binding("b.go::C#param:config", "b.go", graph.KindParam),
	}
	got, _ := diversifyByFile(nodes, nil, 3)
	want := []string{"Config", "LoadConfig", "ConfigPath", "parseConfig", "ConfigDir",
		"a.go::A#param:config", "b.go::B#local:config@+1", "b.go::C#param:config"}
	if ids := divIDs(got); !equalStrings(ids, want) {
		t.Errorf("diversifyByFile = %v, want %v", ids, want)
	}

	// A query that spells a binding ID can rank bindings first. The capped
	// a.go declaration still drops only to the end of its declarations,
	// while the capped second a.go parameter goes to the very end.
	nodes = []*graph.Node{
		binding("a.go::A#param:config", "a.go", graph.KindParam),
		binding("a.go::B#param:config", "a.go", graph.KindParam),
		divNode("Config", "a.go"),
		divNode("LoadConfig", "b.go"),
	}
	got, _ = diversifyByFile(nodes, nil, 1)
	want = []string{"a.go::A#param:config", "LoadConfig", "Config", "a.go::B#param:config"}
	if ids := divIDs(got); !equalStrings(ids, want) {
		t.Errorf("binding-first list: diversifyByFile = %v, want %v", ids, want)
	}
}

// TestDiversifyByFile_CappedBindingHoldsNoDeclaration pins that a binding
// which is itself capped, and so moves to the end, does not hold a capped
// declaration above the declarations after it; and that a list of only
// bindings diversifies as before.
func TestDiversifyByFile_CappedBindingHoldsNoDeclaration(t *testing.T) {
	local := &graph.Node{ID: "x.go::F#local:x@+1", Name: "x", Kind: graph.KindLocal, FilePath: "x.go"}
	nodes := []*graph.Node{
		divNode("X1", "x.go"), divNode("X2", "x.go"), divNode("X3", "x.go"),
		divNode("X4", "x.go"), local, divNode("E", "e.go"), divNode("F", "f.go"),
	}
	got, _ := diversifyByFile(nodes, nil, 3)
	want := []string{"X1", "X2", "X3", "E", "F", "X4", "x.go::F#local:x@+1"}
	if ids := divIDs(got); !equalStrings(ids, want) {
		t.Errorf("diversifyByFile = %v, want %v", ids, want)
	}

	param := func(id, file string) *graph.Node {
		return &graph.Node{ID: id, Name: "x", Kind: graph.KindParam, FilePath: file}
	}
	nodes = []*graph.Node{
		param("P1", "a.go"), param("P2", "a.go"), param("P3", "a.go"),
		param("P4", "a.go"), param("P5", "b.go"),
	}
	got, _ = diversifyByFile(nodes, nil, 3)
	want = []string{"P1", "P2", "P3", "P5", "P4"}
	if ids := divIDs(got); !equalStrings(ids, want) {
		t.Errorf("all bindings: diversifyByFile = %v, want %v", ids, want)
	}
}
