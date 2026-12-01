package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// upgradedStore builds what an earlier version left in a store: the
// method-set guess linked types to IRunner in C# and in Go, and the override
// pass linked their Run methods to IRunner.Run.
//
//   - Guessed (C#): shares the method name only — the guess and its override
//     must go.
//   - Declared (C#): declares IRunner — its own implements edge, no marker.
//   - Confirmed (C#): the guess was later confirmed by the compiler (origin
//     upgraded in place).
//   - Doubled (C#): guessed, and also declared by a second implements edge.
//   - GoWorker (Go): satisfying the method set is implementing — kept.
func upgradedStore(t *testing.T) *graph.Graph {
	t.Helper()
	const repo = "repo"
	node := func(id, name string, kind graph.NodeKind, language string) *graph.Node {
		return &graph.Node{ID: id, Name: name, Kind: kind, RepoPrefix: repo, Language: language, FilePath: id, StartLine: 1}
	}
	guess := func(from, to string) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeImplements, FilePath: from, Line: 1,
			Meta: map[string]any{"via": MetaViaMethodSetInference}}
	}
	override := func(from, to, origin string) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeOverrides, FilePath: from, Line: 2, Origin: origin}
	}
	g := graph.New()
	nodes := []*graph.Node{
		node("IRunner", "IRunner", graph.KindInterface, "csharp"),
		node("IRunner.Run", "Run", graph.KindMethod, "csharp"),
		node("GoRunner", "Runner", graph.KindInterface, "go"),
		node("GoRunner.Run", "Run", graph.KindMethod, "go"),
	}
	edges := []*graph.Edge{
		{From: "IRunner.Run", To: "IRunner", Kind: graph.EdgeMemberOf},
		{From: "GoRunner.Run", To: "GoRunner", Kind: graph.EdgeMemberOf},
	}
	for _, typ := range []string{"Guessed", "Declared", "Confirmed", "Doubled"} {
		nodes = append(nodes, node(typ, typ, graph.KindType, "csharp"), node(typ+".Run", "Run", graph.KindMethod, "csharp"))
		edges = append(edges, &graph.Edge{From: typ + ".Run", To: typ, Kind: graph.EdgeMemberOf})
	}
	nodes = append(nodes, node("GoWorker", "Worker", graph.KindType, "go"), node("GoWorker.Run", "Run", graph.KindMethod, "go"))
	edges = append(edges, &graph.Edge{From: "GoWorker.Run", To: "GoWorker", Kind: graph.EdgeMemberOf})

	confirmed := guess("Confirmed", "IRunner")
	confirmed.Origin = graph.OriginLSPResolved
	edges = append(edges,
		guess("Guessed", "IRunner"),
		override("Guessed.Run", "IRunner.Run", graph.OriginASTInferred),
		&graph.Edge{From: "Declared", To: "IRunner", Kind: graph.EdgeImplements, FilePath: "Declared", Line: 1, Origin: graph.OriginASTResolved},
		override("Declared.Run", "IRunner.Run", graph.OriginASTResolved),
		confirmed,
		override("Confirmed.Run", "IRunner.Run", graph.OriginLSPResolved),
		guess("Doubled", "IRunner"),
		&graph.Edge{From: "Doubled", To: "IRunner", Kind: graph.EdgeImplements, FilePath: "Doubled", Line: 5, Origin: graph.OriginASTResolved},
		override("Doubled.Run", "IRunner.Run", graph.OriginASTResolved),
		guess("GoWorker", "GoRunner"),
		override("GoWorker.Run", "GoRunner.Run", graph.OriginASTInferred),
	)
	g.AddBatch(nodes, edges)
	return g
}

func hasEdge(g *graph.Graph, from, to string, kind graph.EdgeKind) bool {
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == kind && e.To == to {
			return true
		}
	}
	return false
}

func assertGuessesCleaned(t *testing.T, g *graph.Graph) {
	t.Helper()
	assert.False(t, hasEdge(g, "Guessed", "IRunner", graph.EdgeImplements), "the guessed C# implements edge must go")
	assert.False(t, hasEdge(g, "Guessed.Run", "IRunner.Run", graph.EdgeOverrides), "the override derived from the guess must go")

	for _, typ := range []string{"Declared", "Confirmed", "Doubled"} {
		assert.True(t, hasEdge(g, typ, "IRunner", graph.EdgeImplements), "%s: a declared or confirmed relationship is kept", typ)
		assert.True(t, hasEdge(g, typ+".Run", "IRunner.Run", graph.EdgeOverrides), "%s: its override is kept", typ)
	}
	assert.True(t, hasEdge(g, "GoWorker", "GoRunner", graph.EdgeImplements), "Go matches by shape: its guess is kept")
	assert.True(t, hasEdge(g, "GoWorker.Run", "GoRunner.Run", graph.EdgeOverrides))
}

// TestUpgradedStoreLosesDeclaredLanguageGuesses: a store indexed before the
// method-set guess was limited to shape-matched languages still holds the
// guesses it made for C#. Inference only adds edges, so without a cleanup an
// upgraded store would keep returning them. Each pass that rebuilds the
// hierarchy removes them, and the overrides they produced, while keeping what
// a declaration or the compiler vouches for.
func TestUpgradedStoreLosesDeclaredLanguageGuesses(t *testing.T) {
	t.Run("whole pass", func(t *testing.T) {
		g := upgradedStore(t)
		r := New(g)
		r.InferImplements()
		r.InferOverrides()
		assertGuessesCleaned(t, g)
	})
	t.Run("per-save pass", func(t *testing.T) {
		g := upgradedStore(t)
		r := New(g)
		frontier := map[string]bool{"Guessed": true, "Declared": true, "Confirmed": true, "Doubled": true, "GoWorker": true}
		r.InferImplementsForFrontier(frontier)
		r.InferOverridesForFrontier(frontier)
		assertGuessesCleaned(t, g)
	})
	t.Run("republished rows", func(t *testing.T) {
		// A save that leaves a file's hierarchy unchanged puts its prior
		// implements and overrides rows back without inferring.
		g := upgradedStore(t)
		var prior []*graph.Edge
		for _, typ := range []string{"Guessed", "Declared", "Confirmed", "Doubled", "GoWorker"} {
			for _, id := range []string{typ, typ + ".Run"} {
				for _, e := range g.GetOutEdges(id) {
					if e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeOverrides {
						c := *e
						prior = append(prior, &c)
					}
				}
			}
		}
		require.NotEmpty(t, prior)
		g.AddBatch(nil, prior)
		New(g).DropDeclaredLanguageGuesses(prior)
		assertGuessesCleaned(t, g)
	})
}
