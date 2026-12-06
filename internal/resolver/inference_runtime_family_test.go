package resolver

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// runtimeFamilyTypes and runtimeFamilyInterfaces are the languages of a
// mixed repository in which every type has a method "start" and every
// interface requires only "start".
var (
	runtimeFamilyTypes      = []string{"typescript", "javascript", "vue", "java", "kotlin", "swift", "objc", "python", "go"}
	runtimeFamilyInterfaces = []string{"typescript", "java", "swift", "protobuf"}
)

func runtimeFamilyType(language string) string  { return language + "::Engine" }
func runtimeFamilyIface(language string) string { return language + "::Starter" }

// runtimeFamilyGraph builds the repository; guesses are extra stored edges.
func runtimeFamilyGraph(guesses ...*graph.Edge) *graph.Graph {
	const repo = "repo"
	var nodes []*graph.Node
	var edges []*graph.Edge
	for _, language := range runtimeFamilyInterfaces {
		nodes = append(nodes, &graph.Node{ID: runtimeFamilyIface(language), Kind: graph.KindInterface, Name: "Starter",
			RepoPrefix: repo, Language: language, FilePath: runtimeFamilyIface(language), StartLine: 1,
			Meta: map[string]any{"methods": []string{"start"}}})
	}
	for _, language := range runtimeFamilyTypes {
		typ := runtimeFamilyType(language)
		nodes = append(nodes,
			&graph.Node{ID: typ, Kind: graph.KindType, Name: "Engine", RepoPrefix: repo, Language: language, FilePath: typ, StartLine: 1},
			&graph.Node{ID: typ + ".start", Kind: graph.KindMethod, Name: "start", RepoPrefix: repo, Language: language, FilePath: typ, StartLine: 2})
		edges = append(edges, &graph.Edge{From: typ + ".start", To: typ, Kind: graph.EdgeMemberOf})
	}
	g := graph.New()
	g.AddBatch(nodes, append(edges, guesses...))
	return g
}

// runtimeFamilyImplements lists, per type language, the interface languages
// the type has an implements edge to.
func runtimeFamilyImplements(g *graph.Graph) map[string][]string {
	out := make(map[string][]string)
	for _, typeLanguage := range runtimeFamilyTypes {
		for _, e := range g.GetOutEdges(runtimeFamilyType(typeLanguage)) {
			if e.Kind != graph.EdgeImplements {
				continue
			}
			for _, ifaceLanguage := range runtimeFamilyInterfaces {
				if e.To == runtimeFamilyIface(ifaceLanguage) {
					out[typeLanguage] = append(out[typeLanguage], ifaceLanguage)
				}
			}
		}
		sort.Strings(out[typeLanguage])
	}
	return out
}

// wantRuntimeFamilyImplements: a type matches the interfaces of languages that
// share its runtime, and every Protocol Buffers service. Kotlin and Objective-C
// types get no guess at all: their extractors emit the declared edge, which is
// how a Kotlin class implements a Java interface or an Objective-C class
// adopts a Swift protocol.
var wantRuntimeFamilyImplements = map[string][]string{
	"typescript": {"protobuf", "typescript"},
	"javascript": {"protobuf", "typescript"},
	"vue":        {"protobuf", "typescript"},
	"java":       {"java", "protobuf"},
	"swift":      {"protobuf", "swift"},
	"python":     {"protobuf"},
	"go":         {"protobuf"},
}

func runtimeFamilyFrontier() map[string]bool {
	frontier := make(map[string]bool)
	for _, language := range runtimeFamilyTypes {
		frontier[runtimeFamilyType(language)] = true
	}
	for _, language := range runtimeFamilyInterfaces {
		frontier[runtimeFamilyIface(language)] = true
	}
	return frontier
}

// TestInferImplementsOnlyWithinARuntime: the method-set guess matched a type
// against every interface in its repository, whatever language either was
// written in, so in a mixed repository a Python or Swift class was reported as
// implementing a TypeScript interface that shared a method name. A type can
// only implement an interface of its own language, of a language compiled to
// the same runtime, or of an interface definition language.
func TestInferImplementsOnlyWithinARuntime(t *testing.T) {
	t.Run("whole pass", func(t *testing.T) {
		g := runtimeFamilyGraph()
		New(g).InferImplements()
		assert.Equal(t, wantRuntimeFamilyImplements, runtimeFamilyImplements(g))
	})
	t.Run("per-save pass", func(t *testing.T) {
		g := runtimeFamilyGraph()
		New(g).InferImplementsForFrontier(runtimeFamilyFrontier())
		assert.Equal(t, wantRuntimeFamilyImplements, runtimeFamilyImplements(g))
	})
}

// TestUpgradedStoreLosesCrossRuntimeGuesses: a store indexed before the guess
// was limited to one runtime still holds the cross-language guesses, and the
// overrides derived from them. Each pass that rebuilds the hierarchy removes
// them and keeps the guesses the rule still allows. A stored guess from a
// Kotlin type goes too: Kotlin now declares its implementations, so the guess
// no longer runs for it.
func TestUpgradedStoreLosesCrossRuntimeGuesses(t *testing.T) {
	stale := func() []*graph.Edge {
		guess := func(typeLanguage, ifaceLanguage string) *graph.Edge {
			return &graph.Edge{From: runtimeFamilyType(typeLanguage), To: runtimeFamilyIface(ifaceLanguage),
				Kind: graph.EdgeImplements, FilePath: runtimeFamilyType(typeLanguage), Line: 1,
				Meta: map[string]any{"via": MetaViaMethodSetInference}}
		}
		return []*graph.Edge{
			guess("python", "typescript"),
			guess("swift", "java"),
			guess("go", "protobuf"),
			guess("kotlin", "java"),
			guess("javascript", "typescript"),
		}
	}
	assertCleaned := func(t *testing.T, g *graph.Graph) {
		t.Helper()
		got := runtimeFamilyImplements(g)
		assert.NotContains(t, got["python"], "typescript", "a Python class cannot implement a TypeScript interface")
		assert.NotContains(t, got["swift"], "java", "a Swift class cannot implement a Java interface")
		assert.Contains(t, got["go"], "protobuf", "a server implementing a service is kept")
		assert.Contains(t, got["javascript"], "typescript", "a JavaScript class can implement a TypeScript interface")
		assert.NotContains(t, got["kotlin"], "java", "a Kotlin class implements a Java interface by declaring it, not by guess")
	}
	t.Run("whole pass", func(t *testing.T) {
		g := runtimeFamilyGraph(stale()...)
		New(g).InferImplements()
		assertCleaned(t, g)
		assert.Equal(t, wantRuntimeFamilyImplements, runtimeFamilyImplements(g))
	})
	t.Run("per-save pass", func(t *testing.T) {
		g := runtimeFamilyGraph(stale()...)
		New(g).InferImplementsForFrontier(map[string]bool{
			runtimeFamilyType("python"): true, runtimeFamilyType("swift"): true,
			runtimeFamilyType("go"): true, runtimeFamilyType("kotlin"): true,
			runtimeFamilyType("javascript"): true,
		})
		assertCleaned(t, g)
	})
	t.Run("republished rows", func(t *testing.T) {
		prior := stale()
		g := runtimeFamilyGraph(prior...)
		require.Len(t, prior, 5)
		New(g).DropDeclaredLanguageGuesses(prior)
		assertCleaned(t, g)
	})
}

func TestMethodSetGuessAllowed(t *testing.T) {
	for _, tc := range []struct {
		typeLanguage, ifaceLanguage string
		want                        bool
	}{
		{"go", "go", true},
		{"kotlin", "java", true},
		{"java", "scala", true},
		{"objc", "swift", true},
		{"javascript", "typescript", true},
		{"svelte", "typescript", true},
		{"astro", "typescript", true},
		{"python", "protobuf", true},
		{"", "", true},
		{"python", "typescript", false},
		{"swift", "java", false},
		{"go", "typescript", false},
		{"typescript", "java", false},
		{"protobuf", "go", false},
		{"mql", "cpp", false},
	} {
		assert.Equal(t, tc.want, methodSetGuessAllowed(tc.typeLanguage, tc.ifaceLanguage),
			"%q type, %q interface", tc.typeLanguage, tc.ifaceLanguage)
	}
}
