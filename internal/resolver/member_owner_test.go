package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A type of another repository never becomes the owner of a member, whatever
// pass decides the link.
func TestMembersStayInTheirRepository(t *testing.T) {
	for language, ext := range map[string]string{"rust": ".rs", "swift": ".swift"} {
		for repo, want := range map[string]string{"a": "a/src/queue" + ext + "::Queue", "b": "unresolved::Queue"} {
			t.Run(language+" in "+repo, func(t *testing.T) {
				g := graph.New()
				g.AddNode(&graph.Node{ID: repo + "/src/queue" + ext + "::Queue", Name: "Queue", Kind: graph.KindType, Language: language, FilePath: repo + "/src/queue" + ext, RepoPrefix: repo})
				push := &graph.Node{ID: "a/src/ops" + ext + "::Queue.push", Name: "push", Kind: graph.KindMethod, Language: language, FilePath: "a/src/ops" + ext, RepoPrefix: "a"}
				g.AddNode(push)
				g.AddEdge(&graph.Edge{From: push.ID, To: "unresolved::Queue", Kind: graph.EdgeMemberOf, FilePath: push.FilePath, Line: 1, Meta: map[string]any{"rust_path": "crate::queue::Queue"}})

				New(g).ResolveAll()
				NewCrossRepo(g).ResolveAll()

				require.Equal(t, want, g.GetOutEdges(push.ID)[0].To)
			})
		}
	}
}
