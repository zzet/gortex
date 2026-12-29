package resolver

import (
	"strconv"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestInferOverrides_MatchesByMethodName builds a small graph with
// child & parent classes, then asserts that InferOverrides materialises
// EdgeOverrides for each child method whose name matches a parent
// method.
func TestInferOverrides_MatchesByMethodName(t *testing.T) {
	g := graph.New()

	parent := &graph.Node{ID: "p.ts::Animal", Kind: graph.KindType, Name: "Animal", Language: "typescript"}
	child := &graph.Node{ID: "p.ts::Dog", Kind: graph.KindType, Name: "Dog", Language: "typescript"}
	parentSpeak := &graph.Node{ID: "p.ts::Animal.speak", Kind: graph.KindMethod, Name: "speak", Language: "typescript", FilePath: "p.ts", StartLine: 5}
	parentEat := &graph.Node{ID: "p.ts::Animal.eat", Kind: graph.KindMethod, Name: "eat", Language: "typescript", FilePath: "p.ts", StartLine: 8}
	childSpeak := &graph.Node{ID: "p.ts::Dog.speak", Kind: graph.KindMethod, Name: "speak", Language: "typescript", FilePath: "p.ts", StartLine: 15}
	childRun := &graph.Node{ID: "p.ts::Dog.run", Kind: graph.KindMethod, Name: "run", Language: "typescript", FilePath: "p.ts", StartLine: 18}

	for _, n := range []*graph.Node{parent, child, parentSpeak, parentEat, childSpeak, childRun} {
		g.AddNode(n)
	}
	// Membership.
	g.AddEdge(&graph.Edge{From: parentSpeak.ID, To: parent.ID, Kind: graph.EdgeMemberOf, FilePath: "p.ts", Line: 5})
	g.AddEdge(&graph.Edge{From: parentEat.ID, To: parent.ID, Kind: graph.EdgeMemberOf, FilePath: "p.ts", Line: 8})
	g.AddEdge(&graph.Edge{From: childSpeak.ID, To: child.ID, Kind: graph.EdgeMemberOf, FilePath: "p.ts", Line: 15})
	g.AddEdge(&graph.Edge{From: childRun.ID, To: child.ID, Kind: graph.EdgeMemberOf, FilePath: "p.ts", Line: 18})
	// Hierarchy edge.
	g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, FilePath: "p.ts", Line: 10, Origin: graph.OriginASTResolved})

	r := New(g)
	added := r.InferOverrides()
	if added != 1 {
		t.Fatalf("expected 1 override, got %d", added)
	}

	// Walk overrides edges from the child speak method and check it
	// targets the parent speak method.
	out := g.GetOutEdges(childSpeak.ID)
	var found bool
	for _, e := range out {
		if e.Kind == graph.EdgeOverrides && e.To == parentSpeak.ID {
			found = true
			if e.Origin != graph.OriginASTResolved {
				t.Errorf("expected origin ast_resolved, got %q", e.Origin)
			}
		}
	}
	if !found {
		t.Fatal("expected EdgeOverrides Dog.speak → Animal.speak")
	}

	// The only-in-child method should have no override.
	for _, e := range g.GetOutEdges(childRun.ID) {
		if e.Kind == graph.EdgeOverrides {
			t.Fatalf("Dog.run should not override anything; got %v", e)
		}
	}
}

// TestInferOverrides_RespectsMinTier promotes inferred edges to the
// appropriate origin based on the parent edge.
func TestInferOverrides_RespectsMinTier(t *testing.T) {
	g := graph.New()
	parent := &graph.Node{ID: "i.ts::I", Kind: graph.KindInterface, Name: "I", Language: "typescript"}
	child := &graph.Node{ID: "i.ts::C", Kind: graph.KindType, Name: "C", Language: "typescript"}
	pm := &graph.Node{ID: "i.ts::I.do", Kind: graph.KindMethod, Name: "do", Language: "typescript", FilePath: "i.ts", StartLine: 1}
	cm := &graph.Node{ID: "i.ts::C.do", Kind: graph.KindMethod, Name: "do", Language: "typescript", FilePath: "i.ts", StartLine: 5}
	for _, n := range []*graph.Node{parent, child, pm, cm} {
		g.AddNode(n)
	}
	g.AddEdge(&graph.Edge{From: pm.ID, To: parent.ID, Kind: graph.EdgeMemberOf})
	g.AddEdge(&graph.Edge{From: cm.ID, To: child.ID, Kind: graph.EdgeMemberOf})
	// Implements with a heuristic origin.
	g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeImplements, Origin: graph.OriginASTInferred})

	r := New(g)
	added := r.InferOverrides()
	if added != 1 {
		t.Fatalf("added=%d", added)
	}
	for _, e := range g.GetOutEdges(cm.ID) {
		if e.Kind == graph.EdgeOverrides {
			if e.Origin != graph.OriginASTInferred {
				t.Errorf("expected ast_inferred, got %q", e.Origin)
			}
		}
	}
}

// TestInferOverrides_OverloadsMatchByParameters pins that each overload
// overrides the parent method with the same parameters, and that a static
// method of the same name overrides nothing (#3576).
func TestInferOverrides_OverloadsMatchByParameters(t *testing.T) {
	g := graph.New()
	parent := &graph.Node{ID: "b.java::Builder", Kind: graph.KindType, Name: "Builder", Language: "java"}
	child := &graph.Node{ID: "r.java::Reflection", Kind: graph.KindType, Name: "Reflection", Language: "java"}
	method := func(id, name string, line int, params ...string) *graph.Node {
		node := &graph.Node{ID: id, Kind: graph.KindMethod, Name: name, Language: "java", FilePath: id[:strings.Index(id, "::")], StartLine: line, Meta: map[string]any{"param_count": len(params)}}
		g.AddNode(node)
		for i, typ := range params {
			param := &graph.Node{ID: id + "#param:" + typ, Kind: graph.KindParam, Name: "p" + strconv.Itoa(i), Language: "java", Meta: map[string]any{"position": i, "type": typ}}
			g.AddNode(param)
			g.AddEdge(&graph.Edge{From: param.ID, To: id, Kind: graph.EdgeParamOf})
		}
		return node
	}
	g.AddNode(parent)
	g.AddNode(child)
	parentOne := method("b.java::Builder.toString(Object)", "toString", 4, "Object")
	parentFour := method("b.java::Builder.toString(Object,Style,boolean,String)", "toString", 8, "Object", "Style", "boolean", "String")
	childOne := method("r.java::Reflection.toString()", "toString", 12)
	childStatic := method("r.java::Reflection.toString(Object,Style)", "toString", 20, "Object", "Style")
	childStatic.Meta["is_static"] = true
	childFour := method("r.java::Reflection.toString(Object,Style,boolean,String)", "toString", 30, "Object", "Style", "boolean", "String")
	for _, m := range []*graph.Node{parentOne, parentFour, childOne, childStatic, childFour} {
		owner := parent.ID
		if strings.HasPrefix(m.ID, "r.java") {
			owner = child.ID
		}
		g.AddEdge(&graph.Edge{From: m.ID, To: owner, Kind: graph.EdgeMemberOf})
	}
	g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})

	if added := New(g).InferOverrides(); added != 2 {
		t.Fatalf("added=%d, want 2", added)
	}
	overrides := map[string]string{}
	for _, m := range []*graph.Node{childOne, childStatic, childFour} {
		for _, e := range g.GetOutEdges(m.ID) {
			if e.Kind == graph.EdgeOverrides {
				overrides[m.ID] = e.To
			}
		}
	}
	if overrides[childFour.ID] != parentFour.ID {
		t.Errorf("four-parameter toString overrides %q, want %q", overrides[childFour.ID], parentFour.ID)
	}
	if overrides[childOne.ID] != parentOne.ID {
		t.Errorf("no-parameter toString overrides %q, want %q", overrides[childOne.ID], parentOne.ID)
	}
	if _, ok := overrides[childStatic.ID]; ok {
		t.Errorf("static toString overrides %q, want nothing", overrides[childStatic.ID])
	}
}

// TestInferOverrides_OverloadChoiceSurvivesIndexOrder indexes the same two
// overloads with the member edges written in opposite orders. The link must
// not follow whichever row was written last (#3576).
func TestInferOverrides_OverloadChoiceSurvivesIndexOrder(t *testing.T) {
	build := func(childFirst bool) map[string]string {
		g := graph.New()
		parent := &graph.Node{ID: "p.java::Style", Kind: graph.KindType, Name: "Style", Language: "java"}
		child := &graph.Node{ID: "c.java::Recursive", Kind: graph.KindType, Name: "Recursive", Language: "java"}
		g.AddNode(parent)
		g.AddNode(child)
		add := func(id, name string, line int, params ...string) {
			g.AddNode(&graph.Node{ID: id, Kind: graph.KindMethod, Name: name, Language: "java", FilePath: id[:strings.Index(id, "::")], StartLine: line, Meta: map[string]any{"param_count": len(params)}})
			for i, typ := range params {
				param := id + "#param:" + typ
				g.AddNode(&graph.Node{ID: param, Kind: graph.KindParam, Name: "p" + strconv.Itoa(i), Language: "java", Meta: map[string]any{"position": i, "type": typ}})
				g.AddEdge(&graph.Edge{From: param, To: id, Kind: graph.EdgeParamOf})
			}
		}
		add("p.java::Style.append(Object)", "append", 2, "Object")
		add("p.java::Style.append(String)", "append", 6, "String")
		add("c.java::Recursive.append(String)", "append", 12, "String")
		add("c.java::Recursive.append(Object)", "append", 18, "Object")
		members := [][2]string{
			{"p.java::Style.append(Object)", parent.ID},
			{"p.java::Style.append(String)", parent.ID},
			{"c.java::Recursive.append(String)", child.ID},
			{"c.java::Recursive.append(Object)", child.ID},
		}
		if childFirst {
			members[0], members[2] = members[2], members[0]
			members[1], members[3] = members[3], members[1]
		}
		for _, member := range members {
			g.AddEdge(&graph.Edge{From: member[0], To: member[1], Kind: graph.EdgeMemberOf})
		}
		g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})
		New(g).InferOverrides()
		got := map[string]string{}
		for _, id := range []string{"c.java::Recursive.append(String)", "c.java::Recursive.append(Object)"} {
			for _, e := range g.GetOutEdges(id) {
				if e.Kind == graph.EdgeOverrides {
					got[id] = e.To
				}
			}
		}
		return got
	}

	forward := build(false)
	reversed := build(true)
	for child, parent := range map[string]string{
		"c.java::Recursive.append(String)": "p.java::Style.append(String)",
		"c.java::Recursive.append(Object)": "p.java::Style.append(Object)",
	} {
		if forward[child] != parent || reversed[child] != parent {
			t.Errorf("%s overrides %q and %q, want %q in both orders", child, forward[child], reversed[child], parent)
		}
	}
}

// TestInferOverrides_Idempotent runs the pass twice and confirms no
// duplicate edges are emitted.
func TestInferOverrides_Idempotent(t *testing.T) {
	g := graph.New()
	parent := &graph.Node{ID: "x.go::P", Kind: graph.KindType, Name: "P", Language: "go"}
	child := &graph.Node{ID: "x.go::C", Kind: graph.KindType, Name: "C", Language: "go"}
	pm := &graph.Node{ID: "x.go::P.f", Kind: graph.KindMethod, Name: "f", Language: "go"}
	cm := &graph.Node{ID: "x.go::C.f", Kind: graph.KindMethod, Name: "f", Language: "go"}
	for _, n := range []*graph.Node{parent, child, pm, cm} {
		g.AddNode(n)
	}
	g.AddEdge(&graph.Edge{From: pm.ID, To: parent.ID, Kind: graph.EdgeMemberOf})
	g.AddEdge(&graph.Edge{From: cm.ID, To: child.ID, Kind: graph.EdgeMemberOf})
	g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})

	r := New(g)
	if added := r.InferOverrides(); added != 1 {
		t.Fatalf("first run added=%d", added)
	}
	if added := r.InferOverrides(); added != 0 {
		t.Fatalf("second run should add 0, got %d", added)
	}
}
