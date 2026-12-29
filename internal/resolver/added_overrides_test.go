package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A .vue file sees the classes of every language, a TypeScript file those of its own
// family. So the answer for one of them doesn't hold for the other, whoever asks first.
func TestNearerMethodIsAskedPerLanguageOfTheCaller(t *testing.T) {
	g := graph.New()
	add := func(id, name, file, language string, kind graph.NodeKind, meta map[string]any) {
		g.AddNode(&graph.Node{ID: id, Name: name, FilePath: file, Language: language, Kind: kind, Meta: meta})
	}
	for _, class := range [][3]string{{"Token", "Token.ts", "typescript"}, {"Box", "Box.vue", "vue"}, {"Row", "Row.ts", "typescript"}} {
		add(class[1]+"::"+class[0], class[0], class[1], class[2], graph.KindType, nil)
	}
	add("Token.ts::Token.mark", "mark", "Token.ts", "typescript", graph.KindMethod, map[string]any{"receiver": "Token"})
	add("Box.vue::Box.mark", "mark", "Box.vue", "vue", graph.KindMethod, map[string]any{"receiver": "Box"})
	g.AddEdge(&graph.Edge{From: "Row.ts::Row", To: "Box.vue::Box", Kind: graph.EdgeExtends, FilePath: "Row.ts", Line: 1})
	g.AddEdge(&graph.Edge{From: "Box.vue::Box", To: "Token.ts::Token", Kind: graph.EdgeExtends, FilePath: "Box.vue", Line: 1})
	callers := map[string]string{"A.ts": "typescript", "B.vue": "vue", "C.ts": "typescript", "D.vue": "vue"}
	for file, language := range callers {
		add(file+"::run", "run", file, language, graph.KindFunction, nil)
		g.AddEdge(&graph.Edge{
			From: file + "::run", To: "Token.ts::Token.mark", Kind: graph.EdgeCalls, FilePath: file, Line: 2,
			Origin: graph.OriginASTResolved, Confidence: 0.85, Meta: map[string]any{"receiver_type": "Row"},
		})
	}
	r := New(g)
	frontier := r.collectIncrementalFileFrontier([]string{"Box.vue"})
	r.parkOverriddenCalls(&frontier, &ResolveStats{})
	for file, language := range callers {
		want := "Token.ts::Token.mark"
		if language == "vue" {
			want = "unresolved::*.mark"
		}
		calls := g.GetOutEdges(file + "::run")
		require.Len(t, calls, 1, file)
		require.Equal(t, want, calls[0].To, file)
	}
}

// The save unlinks the call after it has counted what waits. If another name of the file
// is over the limit, the pages come to the call as well.
func TestCallOfANearerMethodIsLinkedPastTheIncomingLimit(t *testing.T) {
	for _, single := range []bool{false, true} {
		g := graph.New()
		method := func(id, name, file, receiver string) *graph.Node {
			return &graph.Node{ID: id, Name: name, FilePath: file, Language: "typescript", Kind: graph.KindMethod, Meta: map[string]any{"receiver": receiver}}
		}
		class := func(file, name string) *graph.Node {
			return &graph.Node{ID: file + "::" + name, Name: name, FilePath: file, Language: "typescript", Kind: graph.KindType}
		}
		edges := []*graph.Edge{
			{From: "Box.ts::Box", To: "Token.ts::Token", Kind: graph.EdgeExtends, FilePath: "Box.ts", Line: 1},
			{From: "Run.ts::run", To: "Token.ts::Token.mark", Kind: graph.EdgeCalls, FilePath: "Run.ts", Line: 2,
				Origin: graph.OriginASTResolved, Confidence: 0.85, Meta: map[string]any{"receiver_type": "Box"}},
		}
		for line := range graph.MaxIncomingSourceCandidateRows + 1 {
			edges = append(edges, &graph.Edge{From: "Many.ts::many", To: graph.UnresolvedMarker + "*.size", Kind: graph.EdgeCalls, FilePath: "Many.ts", Line: line})
		}
		g.AddBatch([]*graph.Node{
			class("Token.ts", "Token"), method("Token.ts::Token.mark", "mark", "Token.ts", "Token"),
			class("Box.ts", "Box"), method("Box.ts::Box.mark", "mark", "Box.ts", "Box"), method("Box.ts::Box.size", "size", "Box.ts", "Box"),
			{ID: "Run.ts::run", Name: "run", FilePath: "Run.ts", Language: "typescript", Kind: graph.KindFunction},
			{ID: "Many.ts::many", Name: "many", FilePath: "Many.ts", Language: "typescript", Kind: graph.KindFunction},
		}, edges)
		r := New(g)
		if single {
			r.ResolveFileAndIncoming("Box.ts")
		} else {
			r.ResolveFilesAndIncoming([]string{"Box.ts"})
		}
		calls := g.GetOutEdges("Run.ts::run")
		require.Len(t, calls, 1)
		require.Equal(t, "Box.ts::Box.mark", calls[0].To, "single %v", single)
	}
}
