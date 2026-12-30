package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

// An ambiguous member call whose same-name candidates are overrides sharing a
// common supertype fans out to every override at the speculative tier, matching
// the language server's call-hierarchy semantics. Unrelated same-name methods
// are left ambiguous.
func TestResolveJavaOverrideDispatch(t *testing.T) {
	g := graph.New()
	baseF := "src/main/java/org/example/model/NamedEntity.java"
	ownerF := "src/main/java/org/example/owner/Owner.java"
	sysF := "src/main/java/org/example/system/PropertiesLogger.java"
	widgetF := "src/main/java/org/example/ui/Widget.java"

	for _, f := range []string{baseF, ownerF, sysF, widgetF} {
		g.AddNode(&graph.Node{ID: f, Kind: graph.KindFile, Name: f, FilePath: f, Language: "java"})
	}
	// Hierarchy recorded via scope_parent (how the Java extractor records a
	// superclass — regular `extends` is not a graph EdgeExtends): both Owner
	// and NamedEntity extend BaseEntity, so they share it as a common ancestor.
	g.AddNode(&graph.Node{ID: baseF + "::NamedEntity", Kind: graph.KindType, Name: "NamedEntity", FilePath: baseF, Language: "java", Meta: map[string]any{"scope_parent": "BaseEntity"}})
	g.AddNode(&graph.Node{ID: ownerF + "::Owner", Kind: graph.KindType, Name: "Owner", FilePath: ownerF, Language: "java", Meta: map[string]any{"scope_parent": "Person"}})
	g.AddNode(&graph.Node{ID: ownerF + "::Person", Kind: graph.KindType, Name: "Person", FilePath: ownerF, Language: "java", Meta: map[string]any{"scope_parent": "BaseEntity"}})
	// Both override toString.
	g.AddNode(&graph.Node{ID: baseF + "::NamedEntity.toString", Kind: graph.KindMethod, Name: "toString", FilePath: baseF, Language: "java", Meta: map[string]any{"receiver": "NamedEntity"}})
	g.AddNode(&graph.Node{ID: ownerF + "::Owner.toString", Kind: graph.KindMethod, Name: "toString", FilePath: ownerF, Language: "java", Meta: map[string]any{"receiver": "Owner"}})
	// An unrelated Widget.render in a separate hierarchy — must NOT join.
	g.AddNode(&graph.Node{ID: widgetF + "::Widget", Kind: graph.KindType, Name: "Widget", FilePath: widgetF, Language: "java"})
	g.AddNode(&graph.Node{ID: widgetF + "::Widget.render", Kind: graph.KindMethod, Name: "render", FilePath: widgetF, Language: "java", Meta: map[string]any{"receiver": "Widget"}})

	caller := sysF + "::PropertiesLogger.printProperties"
	g.AddNode(&graph.Node{ID: caller, Kind: graph.KindMethod, Name: "printProperties", FilePath: sysF, Language: "java", Meta: map[string]any{"receiver": "PropertiesLogger"}})
	// sourceProperty.toString() at two call sites, receiver type unknown.
	g.AddEdge(&graph.Edge{From: caller, To: "unresolved::*.toString", Kind: graph.EdgeCalls, FilePath: sysF, Line: 125})
	g.AddEdge(&graph.Edge{From: caller, To: "unresolved::*.toString", Kind: graph.EdgeCalls, FilePath: sysF, Line: 127})
	// A lone-candidate call that must NOT fan out (only render exists).
	g.AddEdge(&graph.Edge{From: caller, To: "unresolved::*.render", Kind: graph.EdgeCalls, FilePath: sysF, Line: 130})

	r := New(g)
	r.ResolveAll()

	// Every override receives the call at both sites, at the speculative
	// override tier (present in the graph, gated out of default responses).
	for _, target := range []string{baseF + "::NamedEntity.toString", ownerF + "::Owner.toString"} {
		got := map[int]bool{}
		for _, in := range g.GetInEdges(target) {
			if in.Kind == graph.EdgeCalls && in.From == caller {
				assert.Equal(t, "override", in.Meta["dispatch"], "fan-out edge must be marked dispatch=override")
				assert.True(t, in.IsSpeculative(), "override fan-out edge must land at the speculative tier")
				got[in.Line] = true
			}
		}
		assert.True(t, got[125], "toString override %s must receive call site 125", target)
		assert.True(t, got[127], "toString override %s must receive call site 127", target)
	}

	// No `unresolved::*.toString` edge remains — the ambiguity is resolved.
	for _, e := range g.GetOutEdges(caller) {
		assert.NotEqual(t, "unresolved::*.toString", e.To, "no toString call should remain ambiguous after fan-out")
	}
}

// Saving one caller must not dispatch calls in another file or connect
// unrelated receiver types just because their methods share a name.
func TestJavaOverrideDispatchOnSaveIsFileScoped(t *testing.T) {
	g := graph.New()
	for _, name := range []string{"Box", "Bag", "Other"} {
		f := name + ".java"
		typ := &graph.Node{ID: f + "::" + name, Kind: graph.KindType, Name: name, FilePath: f, Language: "java"}
		if name != "Other" {
			typ.Meta = map[string]any{MetaScopeParentClass: "demo.Shape<T>"}
		}
		g.AddNode(typ)
		for _, method := range []string{"area", "draw"} {
			if method == "area" && name == "Other" {
				continue
			}
			g.AddNode(&graph.Node{ID: typ.ID + "." + method, Kind: graph.KindMethod, Name: method,
				FilePath: f, Language: "java", Meta: map[string]any{"receiver": name}})
		}
	}
	for _, f := range []string{"Saved.java", "Untouched.java"} {
		g.AddNode(&graph.Node{ID: f, Name: f, Kind: graph.KindFile, FilePath: f, Language: "java"})
		g.AddNode(&graph.Node{ID: f + "::use", Name: "use", Kind: graph.KindMethod, FilePath: f, Language: "java"})
		for line, name := range []string{"area", "draw"} {
			g.AddEdge(&graph.Edge{From: f + "::use", To: "unresolved::*." + name, Kind: graph.EdgeCalls,
				FilePath: f, Line: line + 1})
		}
	}
	New(g).ResolveFilesAndIncoming([]string{"Saved.java"})
	targets := func(file string) []string {
		var got []string
		for _, e := range g.GetOutEdges(file + "::use") {
			if e.Kind == graph.EdgeCalls {
				got = append(got, e.To)
			}
		}
		return got
	}
	assert.ElementsMatch(t, []string{"Box.java::Box.area", "Bag.java::Bag.area", "unresolved::*.draw"}, targets("Saved.java"))
	assert.ElementsMatch(t, []string{"unresolved::*.area", "unresolved::*.draw"}, targets("Untouched.java"))
}

// The full pass sees the parent chain through a different repository.
// The methods themselves must still belong to the caller's repository.
func TestJavaOverrideDispatchOnSaveFollowsExternalParent(t *testing.T) {
	g := graph.New()
	for _, typ := range []struct{ repo, name, parent string }{
		{"app", "Box", "Shape"},
		{"app", "Bag", "Base"},
		{"lib", "Base", "Shape"},
	} {
		file := typ.repo + "/" + typ.name + ".java"
		id := file + "::" + typ.name
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindType, Name: typ.name, FilePath: file, RepoPrefix: typ.repo,
			Language: "java", Meta: map[string]any{MetaScopeParentClass: typ.parent}})
		g.AddNode(&graph.Node{ID: id + ".area", Kind: graph.KindMethod, Name: "area", FilePath: file, RepoPrefix: typ.repo,
			Language: "java", Meta: map[string]any{"receiver": typ.name}})
	}
	const file = "app/Use.java"
	const from = file + "::use"
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file, RepoPrefix: "app", Language: "java"})
	g.AddNode(&graph.Node{ID: from, Kind: graph.KindMethod, Name: "use", FilePath: file, RepoPrefix: "app", Language: "java"})
	g.AddEdge(&graph.Edge{From: from, To: "unresolved::*.area", Kind: graph.EdgeCalls, FilePath: file, Line: 2})
	New(g).ResolveFilesAndIncoming([]string{file})
	var got []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			assert.True(t, e.IsSpeculative())
			got = append(got, e.To)
		}
	}
	assert.ElementsMatch(t, []string{"app/Box.java::Box.area", "app/Bag.java::Bag.area"}, got)
}
