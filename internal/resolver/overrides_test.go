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
// overrides the parent method with the same parameters, that a Java static
// method overrides nothing, and that mismatched parameter counts are not
// linked when a type has overloads (#3576).
func TestInferOverrides_OverloadsMatchByParameters(t *testing.T) {
	g := graph.New()
	parent := &graph.Node{ID: "b.java::Builder", Kind: graph.KindType, Name: "Builder", Language: "java"}
	child := &graph.Node{ID: "r.java::Reflection", Kind: graph.KindType, Name: "Reflection", Language: "java"}
	method := func(id, name string, line int, params ...string) *graph.Node {
		node := &graph.Node{ID: id, Kind: graph.KindMethod, Name: name, Language: "java", FilePath: id[:strings.Index(id, "::")], StartLine: line, Meta: map[string]any{graph.MetaParamCount: len(params)}}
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
	childZero := method("r.java::Reflection.toString()", "toString", 12)
	childStatic := method("r.java::Reflection.toString(Object,Style)", "toString", 20, "Object", "Style")
	childStatic.Meta["is_static"] = true
	childFour := method("r.java::Reflection.toString(Object,Style,boolean,String)", "toString", 30, "Object", "Style", "boolean", "String")
	for _, m := range []*graph.Node{parentOne, parentFour, childZero, childStatic, childFour} {
		owner := parent.ID
		if strings.HasPrefix(m.ID, "r.java") {
			owner = child.ID
		}
		g.AddEdge(&graph.Edge{From: m.ID, To: owner, Kind: graph.EdgeMemberOf})
	}
	g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})

	if added := New(g).InferOverrides(); added != 1 {
		t.Fatalf("added=%d, want 1", added)
	}
	overrides := map[string]string{}
	for _, m := range []*graph.Node{childZero, childStatic, childFour} {
		for _, e := range g.GetOutEdges(m.ID) {
			if e.Kind == graph.EdgeOverrides {
				overrides[m.ID] = e.To
			}
		}
	}
	if overrides[childFour.ID] != parentFour.ID {
		t.Errorf("four-parameter toString overrides %q, want %q", overrides[childFour.ID], parentFour.ID)
	}
	if _, ok := overrides[childZero.ID]; ok {
		t.Errorf("no-parameter toString overrides %q, want nothing", overrides[childZero.ID])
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
			g.AddNode(&graph.Node{ID: id, Kind: graph.KindMethod, Name: name, Language: "java", FilePath: id[:strings.Index(id, "::")], StartLine: line})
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

// TestInferOverrides_ExtraChildOverloadGetsNoLink ensures an extra overload
// whose parameter count differs from every remaining parent method is left
// unlinked rather than paired by declaration order (#3576).
func TestInferOverrides_ExtraChildOverloadGetsNoLink(t *testing.T) {
	g := graph.New()
	parent := &graph.Node{ID: "p.java::Base", Kind: graph.KindType, Name: "Base", Language: "java"}
	child := &graph.Node{ID: "c.java::Sub", Kind: graph.KindType, Name: "Sub", Language: "java"}
	g.AddNode(parent)
	g.AddNode(child)
	add := func(id, owner string, line int, params ...string) *graph.Node {
		node := &graph.Node{ID: id, Kind: graph.KindMethod, Name: "append", Language: "java", FilePath: id[:strings.Index(id, "::")], StartLine: line}
		g.AddNode(node)
		g.AddEdge(&graph.Edge{From: id, To: owner, Kind: graph.EdgeMemberOf})
		for i, typ := range params {
			param := id + "#param:" + strconv.Itoa(i)
			g.AddNode(&graph.Node{ID: param, Kind: graph.KindParam, Name: "p" + strconv.Itoa(i), Language: "java", Meta: map[string]any{"position": i, "type": typ}})
			g.AddEdge(&graph.Edge{From: param, To: id, Kind: graph.EdgeParamOf})
		}
		return node
	}
	parentOne := add("p.java::Base.append(String)", parent.ID, 2, "String")
	childOne := add("c.java::Sub.append(String)", child.ID, 10, "String")
	childThree := add("c.java::Sub.append(String,int,boolean)", child.ID, 20, "String", "int", "boolean")
	g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})

	if added := New(g).InferOverrides(); added != 1 {
		t.Fatalf("added=%d, want 1", added)
	}
	got := map[string]string{}
	for _, m := range []*graph.Node{childOne, childThree} {
		for _, e := range g.GetOutEdges(m.ID) {
			if e.Kind == graph.EdgeOverrides {
				got[m.ID] = e.To
			}
		}
	}
	if got[childOne.ID] != parentOne.ID {
		t.Errorf("childOne overrides %q, want %q", got[childOne.ID], parentOne.ID)
	}
	if _, ok := got[childThree.ID]; ok {
		t.Errorf("extra overload overrides %q, want nothing", got[childThree.ID])
	}
}

// TestInferOverrides_CountMatchDifferentTypeSpellings checks that the second
// matching round compares parameter count alone when type spellings differ
// (for example T vs Foo, or String... vs String[]) (#3576).
func TestInferOverrides_CountMatchDifferentTypeSpellings(t *testing.T) {
	g := graph.New()
	parent := &graph.Node{ID: "p.java::Comp", Kind: graph.KindType, Name: "Comp", Language: "java"}
	child := &graph.Node{ID: "c.java::Item", Kind: graph.KindType, Name: "Item", Language: "java"}
	g.AddNode(parent)
	g.AddNode(child)
	add := func(id, owner string, line int, params ...string) *graph.Node {
		node := &graph.Node{ID: id, Kind: graph.KindMethod, Name: "compareTo", Language: "java", FilePath: id[:strings.Index(id, "::")], StartLine: line}
		g.AddNode(node)
		g.AddEdge(&graph.Edge{From: id, To: owner, Kind: graph.EdgeMemberOf})
		for i, typ := range params {
			param := id + "#param:" + strconv.Itoa(i)
			g.AddNode(&graph.Node{ID: param, Kind: graph.KindParam, Name: "p" + strconv.Itoa(i), Language: "java", Meta: map[string]any{"position": i, "type": typ}})
			g.AddEdge(&graph.Edge{From: param, To: id, Kind: graph.EdgeParamOf})
		}
		return node
	}
	parentOne := add("p.java::Comp.compareTo(T)", parent.ID, 2, "T")
	parentTwo := add("p.java::Comp.compareTo(T,int)", parent.ID, 6, "T", "int")
	childOne := add("c.java::Item.compareTo(Foo)", child.ID, 12, "Foo")
	childTwo := add("c.java::Item.compareTo(Foo,int)", child.ID, 18, "Foo", "int")
	g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})

	if added := New(g).InferOverrides(); added != 2 {
		t.Fatalf("added=%d, want 2", added)
	}
	got := map[string]string{}
	for _, m := range []*graph.Node{childOne, childTwo} {
		for _, e := range g.GetOutEdges(m.ID) {
			if e.Kind == graph.EdgeOverrides {
				got[m.ID] = e.To
			}
		}
	}
	if got[childOne.ID] != parentOne.ID {
		t.Errorf("compareTo(Foo) overrides %q, want %q", got[childOne.ID], parentOne.ID)
	}
	if got[childTwo.ID] != parentTwo.ID {
		t.Errorf("compareTo(Foo,int) overrides %q, want %q", got[childTwo.ID], parentTwo.ID)
	}
}

// TestInferOverrides_NonJavaClassMethodsStillLink ensures Objective-C '+' and
// Swift 'class func' methods that carry is_static are not dropped by the
// Java-only static skip (#3576).
func TestInferOverrides_NonJavaClassMethodsStillLink(t *testing.T) {
	for _, lang := range []string{"objc", "swift"} {
		t.Run(lang, func(t *testing.T) {
			g := graph.New()
			parent := &graph.Node{ID: "p." + lang + "::Base", Kind: graph.KindType, Name: "Base", Language: lang}
			child := &graph.Node{ID: "c." + lang + "::Sub", Kind: graph.KindType, Name: "Sub", Language: lang}
			pm := &graph.Node{ID: "p." + lang + "::Base.make", Kind: graph.KindMethod, Name: "make", Language: lang, FilePath: "p." + lang, StartLine: 2, Meta: map[string]any{"is_static": true}}
			cm := &graph.Node{ID: "c." + lang + "::Sub.make", Kind: graph.KindMethod, Name: "make", Language: lang, FilePath: "c." + lang, StartLine: 4, Meta: map[string]any{"is_static": true}}
			for _, n := range []*graph.Node{parent, child, pm, cm} {
				g.AddNode(n)
			}
			g.AddEdge(&graph.Edge{From: pm.ID, To: parent.ID, Kind: graph.EdgeMemberOf})
			g.AddEdge(&graph.Edge{From: cm.ID, To: child.ID, Kind: graph.EdgeMemberOf})
			g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})

			if added := New(g).InferOverrides(); added != 1 {
				t.Fatalf("%s: added=%d, want 1", lang, added)
			}
			var found bool
			for _, e := range g.GetOutEdges(cm.ID) {
				if e.Kind == graph.EdgeOverrides && e.To == pm.ID {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: expected class method override %s -> %s", lang, cm.ID, pm.ID)
			}
		})
	}
}

// TestInferOverrides_FrontierMatchesFreshIndex compares InferOverridesForFrontier
// against a fresh InferOverrides pass when the child has a single Java static
// method of the parent's name (#3576).
func TestInferOverrides_FrontierMatchesFreshIndex(t *testing.T) {
	build := func() *graph.Graph {
		g := graph.New()
		parent := &graph.Node{ID: "p.java::Base", Kind: graph.KindType, Name: "Base", Language: "java"}
		child := &graph.Node{ID: "c.java::Sub", Kind: graph.KindType, Name: "Sub", Language: "java"}
		pm := &graph.Node{ID: "p.java::Base.helper", Kind: graph.KindMethod, Name: "helper", Language: "java", FilePath: "p.java", StartLine: 2}
		cm := &graph.Node{ID: "c.java::Sub.helper", Kind: graph.KindMethod, Name: "helper", Language: "java", FilePath: "c.java", StartLine: 5, Meta: map[string]any{"is_static": true}}
		for _, n := range []*graph.Node{parent, child, pm, cm} {
			g.AddNode(n)
		}
		g.AddEdge(&graph.Edge{From: pm.ID, To: parent.ID, Kind: graph.EdgeMemberOf})
		g.AddEdge(&graph.Edge{From: cm.ID, To: child.ID, Kind: graph.EdgeMemberOf})
		g.AddEdge(&graph.Edge{From: child.ID, To: parent.ID, Kind: graph.EdgeExtends, Origin: graph.OriginASTResolved})
		return g
	}
	collect := func(g *graph.Graph) []string {
		var out []string
		for e := range g.EdgesByKind(graph.EdgeOverrides) {
			out = append(out, e.From+"->"+e.To)
		}
		return out
	}

	fresh := build()
	frontier := build()
	freshAdded := New(fresh).InferOverrides()
	frontierAdded := New(frontier).InferOverridesForFrontier(map[string]bool{"c.java::Sub": true})
	if freshAdded != 0 || frontierAdded != 0 {
		t.Fatalf("added fresh=%d frontier=%d, want 0/0", freshAdded, frontierAdded)
	}
	if len(collect(fresh)) != 0 || len(collect(frontier)) != 0 {
		t.Fatalf("overrides fresh=%v frontier=%v, want both empty", collect(fresh), collect(frontier))
	}
}

// TestInferOverrides_SingleChildOptionalParams pins that a single TypeScript
// implementation with optional parameters keeps one override link (to the
// parent's first declaration when no count matches) in both a fresh pass and
// InferOverridesForFrontier, while Java keeps the strict count check (#3576).
func TestInferOverrides_SingleChildOptionalParams(t *testing.T) {
	build := func(lang, ext, methodName string) (*graph.Graph, string, string, string) {
		g := graph.New()
		parentID := "p." + ext + "::Parent"
		childID := "c." + ext + "::Child"
		parent := &graph.Node{ID: parentID, Kind: graph.KindInterface, Name: "Parent", Language: lang}
		child := &graph.Node{ID: childID, Kind: graph.KindType, Name: "Child", Language: lang}
		g.AddNode(parent)
		g.AddNode(child)
		add := func(id, owner string, line int, params ...string) *graph.Node {
			node := &graph.Node{
				ID:        id,
				Kind:      graph.KindMethod,
				Name:      methodName,
				Language:  lang,
				FilePath:  id[:strings.Index(id, "::")],
				StartLine: line,
				Meta:      map[string]any{graph.MetaParamCount: len(params)},
			}
			g.AddNode(node)
			g.AddEdge(&graph.Edge{From: id, To: owner, Kind: graph.EdgeMemberOf})
			for i, typ := range params {
				paramID := id + "#param:" + strconv.Itoa(i)
				g.AddNode(&graph.Node{ID: paramID, Kind: graph.KindParam, Name: "p" + strconv.Itoa(i), Language: lang, Meta: map[string]any{"position": i, "type": typ}})
				g.AddEdge(&graph.Edge{From: paramID, To: id, Kind: graph.EdgeParamOf})
			}
			return node
		}
		p1 := add(parentID+"."+methodName+"(1)", parentID, 4, "where")
		add(parentID+"."+methodName+"(2)", parentID, 8, "where", "a")
		c := add(childID+"."+methodName+"(3)", childID, 12, "where", "a", "b")
		g.AddEdge(&graph.Edge{From: childID, To: parentID, Kind: graph.EdgeImplements, Origin: graph.OriginASTResolved})
		return g, childID, c.ID, p1.ID
	}
	collect := func(g *graph.Graph) []string {
		var out []string
		for e := range g.EdgesByKind(graph.EdgeOverrides) {
			out = append(out, e.From+"->"+e.To)
		}
		return out
	}

	// TypeScript: orWhere(where, a?, b?) keeps one link to the first parent declaration.
	for _, mode := range []string{"fresh", "frontier"} {
		g, childID, cmID, p1ID := build("typescript", "ts", "orWhere")
		var added int
		if mode == "fresh" {
			added = New(g).InferOverrides()
		} else {
			added = New(g).InferOverridesForFrontier(map[string]bool{childID: true})
		}
		want := cmID + "->" + p1ID
		got := collect(g)
		if added != 1 || len(got) != 1 || got[0] != want {
			t.Errorf("typescript/%s: added=%d overrides=%v, want [%s]", mode, added, got, want)
		}
	}

	// Java: strict count rule drops the link when no parent signature has 3 params.
	for _, mode := range []string{"fresh", "frontier"} {
		g, childID, _, _ := build("java", "java", "orWhere")
		var added int
		if mode == "fresh" {
			added = New(g).InferOverrides()
		} else {
			added = New(g).InferOverridesForFrontier(map[string]bool{childID: true})
		}
		got := collect(g)
		if added != 0 || len(got) != 0 {
			t.Errorf("java/%s: added=%d overrides=%v, want empty", mode, added, got)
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
