package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

// declaredImplementsGraph builds, in one repository and one language, an
// interface with a single method Run, a type that declares nothing but has a
// method named Run, and an interface method node the type's method could
// override.
func declaredImplementsGraph(language string) (*graph.Graph, string, string) {
	const repo = "repo"
	iface := "repo/runner::IRunner"
	ifaceRun := iface + ".Run"
	typ := "repo/worker::Worker"
	typRun := typ + ".Run"
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: iface, Kind: graph.KindInterface, Name: "IRunner", RepoPrefix: repo, Language: language, FilePath: "runner", StartLine: 1,
			Meta: map[string]any{"methods": []string{"Run"}}},
		{ID: ifaceRun, Kind: graph.KindMethod, Name: "Run", RepoPrefix: repo, Language: language, FilePath: "runner", StartLine: 2},
		{ID: typ, Kind: graph.KindType, Name: "Worker", RepoPrefix: repo, Language: language, FilePath: "worker", StartLine: 1},
		{ID: typRun, Kind: graph.KindMethod, Name: "Run", RepoPrefix: repo, Language: language, FilePath: "worker", StartLine: 2},
	}, []*graph.Edge{
		{From: ifaceRun, To: iface, Kind: graph.EdgeMemberOf},
		{From: typRun, To: typ, Kind: graph.EdgeMemberOf},
	})
	return g, typ, iface
}

func hasImplements(g *graph.Graph, from, to string) bool {
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeImplements && e.To == to {
			return true
		}
	}
	return false
}

func hasOverrides(g *graph.Graph, from string) bool {
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeOverrides {
			return true
		}
	}
	return false
}

// TestInferImplementsOnlyWhereTheLanguageMatchesByShape pins which languages
// the method-set guess runs for.
//
// The guess says a type implements every interface whose method names it has.
// That is Go's rule. In C# and the other languages where a class implements an
// interface only by declaring it, a type that merely shares a method name
// implements nothing: on real C# repositories indexed with the C# compiler,
// 2,995 of 3,085 guessed type-interface pairs (97%) were wrong. Every wrong
// pair also produced wrong "overrides" links for the matching methods.
//
// The guess is off only where the extractor records the declaration as an
// "implements" edge: C#, VB.NET, PHP, Rust, Razor, and Kotlin, Dart and
// Objective-C (#1760). Java, Swift, Scala and the others record it as a
// reference, so for them the guess is still the only source and stays on.
func TestInferImplementsOnlyWhereTheLanguageMatchesByShape(t *testing.T) {
	for _, language := range []string{"csharp", "vbnet", "php", "rust", "razor", "kotlin", "dart", "objc"} {
		g, typ, iface := declaredImplementsGraph(language)
		r := New(g)
		assert.Zero(t, r.InferImplements(), language)
		assert.False(t, hasImplements(g, typ, iface), "%s: a class implements only what it declares", language)
		r.InferOverrides()
		assert.False(t, hasOverrides(g, typ+".Run"), "%s: no guessed implements, so no guessed override", language)
		assert.Zero(t, r.InferImplementsForFrontier(map[string]bool{typ: true, iface: true}),
			"%s: a per-save pass makes the same decision as the whole pass", language)
	}

	for _, language := range []string{"go", "typescript", "python", "java", "swift", "scala", ""} {
		g, typ, iface := declaredImplementsGraph(language)
		assert.Equal(t, 1, New(g).InferImplements(), "language %q", language)
		assert.True(t, hasImplements(g, typ, iface), "language %q: satisfying the method set is implementing", language)

		g, typ, iface = declaredImplementsGraph(language)
		assert.Equal(t, 1, New(g).InferImplementsForFrontier(map[string]bool{typ: true, iface: true}), "language %q", language)
	}
}
