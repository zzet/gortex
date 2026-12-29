package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

func coReceiverMethods(g graph.Store, repo, file string) {
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file, Language: "go", RepoPrefix: repo})
	g.AddNode(&graph.Node{ID: file + "::A.Size", Kind: graph.KindMethod, Name: "Size", FilePath: file, StartLine: 5, EndLine: 5, Language: "go", RepoPrefix: repo, Meta: map[string]any{"receiver": "A"}})
	g.AddNode(&graph.Node{ID: file + "::B.Size", Kind: graph.KindMethod, Name: "Size", FilePath: file, StartLine: 9, EndLine: 9, Language: "go", RepoPrefix: repo, Meta: map[string]any{"receiver": "B"}})
}

func mergedSizeCall(from, file string, line int, recv, other string) *graph.Edge {
	return &graph.Edge{From: from, To: "unresolved::*.Size", Kind: graph.EdgeCalls, FilePath: file, Line: line,
		Meta: map[string]any{"receiver_type": recv, graph.CoReceiversMeta: []map[string]any{{"receiver_type": other}}}}
}

// coReceiverCalls returns from's call targets; it fails on a bound row that
// still carries a merged list.
func coReceiverCalls(t *testing.T, g graph.Store, from string) []string {
	t.Helper()
	var out []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if !graph.IsUnresolvedTarget(e.To) {
			assert.Nil(t, graph.CoReceivers(e), "bound row %s keeps the list", e.To)
		}
		out = append(out, e.To)
	}
	return out
}

// A merged call is not bound by its position: the resolver binds and splits it.
func TestCoReceiversTakeNoPriorBinding(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "p/use.go::use", Kind: graph.KindFunction, Name: "use", FilePath: "p/use.go", Language: "go", StartLine: 3, EndLine: 3})
	g.AddNode(&graph.Node{ID: "p/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "p/use.go", Language: "go"})
	coReceiverMethods(g, "", "p/t.go")
	e := mergedSizeCall("p/use.go::use", "p/use.go", 3, "A", "B")
	g.AddEdge(e)
	r := New(g)
	r.SetPriorBindings(map[string]PriorBinding{
		PriorBindingKey(e.From, e.Kind, e.Line, e.To): {To: "p/t.go::A.Size", Origin: graph.OriginASTResolved, Confidence: 0.95},
	})
	r.ResolveFilesAndIncoming([]string{"p/use.go"})
	assert.ElementsMatch(t, []string{"p/t.go::A.Size", "p/t.go::B.Size"}, coReceiverCalls(t, g, "p/use.go::use"))
}

// The deferred LSP pass answers for the line, not a receiver: the row it binds
// drops the list.
func TestCoReceiversDroppedByTheDeferredLSPPass(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "p/use.go::use", Kind: graph.KindFunction, Name: "use", FilePath: "p/use.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "p/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "p/use.go", Language: "go"})
	coReceiverMethods(g, "", "p/t.go")
	g.AddEdge(mergedSizeCall("p/use.go::use", "p/use.go", 3, "X", "Y"))
	r := New(g)
	r.SetLSPHelper(&fakeLSPHelper{exts: []string{".go"}, defs: map[lspKey]lspAnswer{
		{path: "p/use.go", line: 3, name: "Size"}: {defPath: "p/t.go", defLine: 5},
	}})
	r.ResolveAll()
	assert.Equal(t, []string{"p/t.go::A.Size"}, coReceiverCalls(t, g, "p/use.go::use"))
}

// The cross-repo pass binds a merged call for one receiver: the row drops the list.
func TestCoReceiversDroppedByTheCrossRepoPass(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	coReceiverMethods(g, "repoB", "repoB/lib/b.go")
	wireImport(g, "repoA/pkg/a.go", "repoB", "repoB/lib/b.go")
	g.AddEdge(mergedSizeCall("repoA/pkg/a.go::Caller", "repoA/pkg/a.go", 10, "A", "B"))
	New(g).ResolveAll()
	NewCrossRepo(g).ResolveAll()
	assert.Equal(t, []string{"repoB/lib/b.go::A.Size"}, coReceiverCalls(t, g, "repoA/pkg/a.go::Caller"))
}
