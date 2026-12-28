package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A save that leaves nothing to resolve still has to move its methods' links
// from the type its own file names to the one they belong to.
func TestSaveWithNothingToResolveLinksMethodsToTheirType(t *testing.T) {
	for lang, ext := range map[string]string{"go": ".go", "csharp": ".cs"} {
		for _, backend := range []string{"memory", "sqlite"} {
			entries := []string{"point", "incoming"}
			if lang == "csharp" {
				// The outgoing pass runs for files that were not re-read, whose
				// Go links are in place; a part's type can still have moved.
				entries = append(entries, "outgoing")
			}
			for _, entry := range entries {
				t.Run(lang+"/"+backend+"/"+entry, func(t *testing.T) {
					store := builtinFrontierStore(t, backend)
					first, saved := "repo/a"+ext, "repo/b"+ext
					node := func(id, name, file string, kind graph.NodeKind) *graph.Node {
						return &graph.Node{ID: id, Kind: kind, Name: name, FilePath: file, Language: lang, RepoPrefix: "repo"}
					}
					nodes := []*graph.Node{
						node(first, "a"+ext, first, graph.KindFile),
						node(saved, "b"+ext, saved, graph.KindFile),
						node(first+"::Box", "Box", first, graph.KindType),
						node(saved+"::Box.Area", "Area", saved, graph.KindMethod),
					}
					if lang == "csharp" { // each part of a partial class is a type of its own
						nodes = append(nodes, node(saved+"::Box", "Box", saved, graph.KindType))
						for _, n := range nodes {
							if n.Kind == graph.KindType {
								n.Meta = map[string]any{graph.MetaPartialIdentity: "||0"}
							}
						}
					}
					store.AddBatch(nodes, []*graph.Edge{
						{From: saved + "::Box.Area", To: saved + "::Box", Kind: graph.EdgeMemberOf, FilePath: saved, Line: 3},
					})
					r := New(store)
					require.Empty(t, collectOutgoingFileFrontier(store, []string{saved}, nil).pending)
					builtinFrontierResolve(r, entry, saved)
					var owners []string
					for _, edge := range store.GetOutEdges(saved + "::Box.Area") {
						if edge.Kind == graph.EdgeMemberOf {
							owners = append(owners, edge.To)
						}
					}
					require.Equal(t, []string{first + "::Box"}, owners)
				})
			}
		}
	}
}
