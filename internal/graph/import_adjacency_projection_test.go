package graph

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGraphImportTargetsBySourceFile(t *testing.T) {
	g := New()
	g.AddBatch([]*Node{
		makeNode("a", "A", KindFunction, "a.go", "go"),
		makeNode("b", "B", KindFunction, "a.go", "go"),
		makeNode("c", "C", KindFunction, "b.go", "go"),
		makeNode("d", "D", KindFunction, "empty.go", "go"),
	}, []*Edge{
		{From: "a", To: "import-a", Kind: EdgeImports, FilePath: "a.go", Line: 1},
		{From: "a", To: "import-a", Kind: EdgeImports, FilePath: "a.go", Line: 2},
		{From: "a", To: "c", Kind: EdgeCalls, FilePath: "a.go", Line: 3},
		{From: "b", To: "pathless", Kind: EdgeImports},
		{From: "c", To: "other-recording-path", Kind: EdgeImports, FilePath: "a.go"},
		{From: "d", To: "a", Kind: EdgeCalls},
		{From: "orphan", To: "not-owned-by-a", Kind: EdgeImports, FilePath: "a.go"},
	})

	paths := []string{"a.go", "b.go", "empty.go", "missing.go", ""}
	want := map[string][]string{}
	for path, nodes := range g.GetFileNodesByPaths(paths) {
		for _, n := range nodes {
			for _, edge := range g.GetOutEdges(n.ID) {
				if edge.Kind == EdgeImports {
					want[path] = append(want[path], edge.To)
				}
			}
		}
	}
	require.ElementsMatch(t, []string{"import-a", "import-a", "pathless"}, want["a.go"])
	require.Equal(t, []string{"other-recording-path"}, want["b.go"])

	got, uncacheable := g.ImportTargetsBySourceFile(append(paths, "a.go"))
	require.Equal(t, want, got)
	require.Equal(t, map[string]struct{}{"a.go": {}, "b.go": {}}, uncacheable)

	require.True(t, g.RemoveEdge("b", "pathless", EdgeImports))
	g.AddEdge(&Edge{From: "b", To: "new-target", Kind: EdgeImports})
	updated, uncacheable := g.ImportTargetsBySourceFile([]string{"a.go"})
	require.Equal(t, map[string]struct{}{"a.go": {}}, uncacheable)
	require.ElementsMatch(t, []string{"import-a", "import-a", "new-target"}, updated["a.go"])
	require.Equal(t, want, got)
}
