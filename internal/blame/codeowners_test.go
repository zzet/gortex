package blame

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/codeowners"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// An owner that CODEOWNERS names by email is the same node as the person blame
// finds. Blame must leave it an owner, at the file that states it.
func TestEnrichGraph_KeepsCodeownersOwner(t *testing.T) {
	const email = "dev@example.com"
	repo := scopeRepo(t, "main.go", "package main\n\nfunc Hello() {}\n", "Dev", email)
	disk, err := store_sqlite.Open(filepath.Join(t.TempDir(), "blame.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	for name, g := range map[string]graph.Store{"memory": graph.New(), "sqlite": disk} {
		t.Run(name, func(t *testing.T) {
			nodes, edges := codeowners.BuildGraphArtifacts("a.py", []string{email}, "python")
			nodes = append(nodes, &graph.Node{ID: "main.go::Hello", Kind: graph.KindFunction, Name: "Hello", FilePath: "main.go", StartLine: 3, EndLine: 3, Language: "go"})
			g.AddBatch(nodes, edges)
			for range 2 {
				_, err := EnrichGraph(g, repo, "")
				require.NoError(t, err)
				owner := g.GetNode(PersonNodeID(email))
				require.True(t, graph.IsCodeownersOwner(owner))
				require.Equal(t, map[string]any{"owner": email, "kind": "person", "email": email}, owner.Meta)
				require.Equal(t, "a.py", owner.FilePath)
				require.Equal(t, "python", owner.Language)
				kinds := map[graph.EdgeKind]int{}
				for _, e := range g.GetOutEdges(owner.ID) {
					kinds[e.Kind]++
				}
				require.Equal(t, map[graph.EdgeKind]int{graph.EdgeOwns: 1, graph.EdgeAuthored: 1}, kinds)
			}
		})
	}
}
