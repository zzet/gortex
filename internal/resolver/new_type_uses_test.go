package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A pass that may not look at all the references waiting for the names of a save still
// links the uses of what the save has newly declared: types first, if the repository has one
// of the name, then methods, each the rarest name first and as far as the limit goes.
func TestRefusedPassLinksUsesOfNewDeclarations(t *testing.T) {
	const limit = graph.MaxIncomingSourceCandidateRows
	file := func(name string) string { return "app/src/" + name + ".java" }
	node := func(path, name string, kind graph.NodeKind) *graph.Node {
		return &graph.Node{ID: path + "::" + name, Kind: kind, Name: name, FilePath: path, Language: "java", RepoPrefix: "app"}
	}
	for _, tc := range []struct {
		name   string
		uses   map[string]int
		calls  int             // of a method that all the types have
		rare   int             // calls of a method that only one has
		gone   int             // more of them, which remember another target
		before map[string]bool // the types that the saved files had already, as interfaces
		twice  string
		note   string // an annotation that the first saved file uses
		linked map[string]int
		over   []any
	}{
		{name: "below the limit", uses: map[string]int{"Area": 3, "Edge": 2}, calls: 5, linked: map[string]int{"Area": 3, "Edge": 2}},
		{name: "too many calls", uses: map[string]int{"Area": 3, "Edge": 2}, calls: limit, rare: 4, gone: 3, linked: map[string]int{"Area": 3, "Edge": 2}, over: []any{"size"}},
		{name: "a type that was there", uses: map[string]int{"Area": 3, "Edge": 2}, calls: limit, before: map[string]bool{"Area": true}, linked: map[string]int{"Edge": 2}, over: []any{"size"}},
		{name: "two types of a name", uses: map[string]int{"Area": 3, "Edge": 2}, calls: limit, twice: "Area", linked: map[string]int{"Edge": 2}, over: []any{"size"}},
		{name: "an annotation of the name", uses: map[string]int{"Area": 3, "Edge": 2}, calls: limit, note: "Area", linked: map[string]int{"Area": 3, "Edge": 2}, over: []any{"size"}},
		{name: "only an annotation", uses: map[string]int{"Edge": 2, "Note": 3}, calls: limit, note: "Note", linked: map[string]int{"Edge": 2}, over: []any{"size"}},
		{name: "too many uses", uses: map[string]int{"Area": limit, "Edge": 2, "Side": 5}, linked: map[string]int{"Edge": 2, "Side": 5}, over: []any{"Area"}},
		{name: "too many uses and calls", uses: map[string]int{"Area": limit, "Edge": 2}, calls: limit, rare: limit - 2, linked: map[string]int{"Edge": 2}, over: []any{"Area", "size"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, caller := graph.New(), file("Calls")
			nodes := []*graph.Node{
				{ID: caller, Kind: graph.KindFile, Name: "Calls.java", FilePath: caller, Language: "java", RepoPrefix: "app"},
				node(caller, "Calls", graph.KindType),
			}
			var edges []*graph.Edge
			wait := func(target string, kind graph.EdgeKind, n int) {
				for range n {
					edges = append(edges, &graph.Edge{From: caller + "::Calls", To: graph.UnresolvedMarker + target, Kind: kind, FilePath: caller, Line: len(edges) + 1})
				}
			}
			var saved []string
			prior := map[string]DeclarationSurface{}
			for _, name := range []string{"Area", "Edge", "Side"} {
				path := file(name)
				method := node(path, name+".size", graph.KindMethod)
				method.Name, method.Meta = "size", map[string]any{"receiver": name}
				if name == "Side" {
					rare := *method
					rare.ID, rare.Name = path+"::Side.fold", "fold"
					nodes = append(nodes, &rare)
				}
				nodes = append(nodes, node(path, name, graph.KindType), method, &graph.Node{ID: path, Kind: graph.KindFile, Name: name + ".java", FilePath: path, Language: "java", RepoPrefix: "app"})
				saved = append(saved, path)
				var had []*graph.Node
				if tc.before[name] {
					had = []*graph.Node{node(path, name, graph.KindInterface)}
				}
				prior[path] = DeclarationSurfaceOf(had)
				wait(name, graph.EdgeReferences, tc.uses[name])
			}
			if tc.twice != "" {
				nodes = append(nodes, node(file("other/"+tc.twice), tc.twice, graph.KindInterface))
			}
			if tc.note != "" {
				note := node(file("Area"), tc.note, graph.KindType)
				note.ID, note.Meta = "app/annotation::java::"+tc.note, map[string]any{"kind": "annotation", "synthetic": true}
				nodes = append(nodes, note)
				wait("Note", graph.EdgeReferences, tc.uses["Note"])
			}
			wait("*.size", graph.EdgeCalls, tc.calls)
			wait("*.fold", graph.EdgeCalls, tc.rare)
			for i := range tc.gone {
				e := &graph.Edge{From: caller + "::Calls", To: file("Gone") + "::Gone.fold", Kind: graph.EdgeCalls, FilePath: caller, Line: len(edges) + i + 1}
				graph.StashRestubProvenance(e)
				e.To = graph.UnresolvedMarker + "*.fold"
				edges = append(edges, e)
			}
			g.AddBatch(nodes, edges)

			logs, observed := observedResolverLogger()
			r := New(g)
			r.SetLogger(logs)
			r.SetPriorDeclarations(prior)
			stats := r.ResolveFilesAndIncomingBounded(saved)
			require.Equal(t, tc.name != "below the limit", stats.IncomingAdmissionRefused)
			got := map[string]int{}
			for name := range tc.uses {
				for _, e := range g.GetInEdges(file(name) + "::" + name) {
					if e.Kind == graph.EdgeReferences {
						got[name]++
					}
				}
			}
			require.Equal(t, tc.linked, got)
			require.Len(t, g.GetInEdges(graph.UnresolvedMarker+"Note"), tc.uses["Note"])
			require.Len(t, g.GetInEdges(graph.UnresolvedMarker+"*.size"), tc.calls, "a method of several types says nothing")
			require.Len(t, g.GetInEdges(file("Side")+"::Side.fold"), tc.rare)
			require.Len(t, g.GetInEdges(graph.UnresolvedMarker+"*.fold"), tc.gone, "a call that remembers its target")
			var over []any
			for _, entry := range observed.FilterMessage("resolver: uses of new declarations are over the limit too").All() {
				over = entry.ContextMap()["rarest"].([]any)
			}
			require.Equal(t, tc.over, over)
		})
	}
}
