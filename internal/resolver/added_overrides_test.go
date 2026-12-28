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
