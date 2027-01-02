package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestWholeFileDiffTakesEverySymbolOfAChangedFile(t *testing.T) {
	g := graph.New()
	for _, n := range []*graph.Node{
		{ID: "app/a.go", Kind: graph.KindFile, FilePath: "app/a.go"},
		{ID: "app/a.go::First", Name: "First", Kind: graph.KindFunction, FilePath: "app/a.go", StartLine: 1, EndLine: 2},
		{ID: "app/a.go::Last", Name: "Last", Kind: graph.KindFunction, FilePath: "app/a.go", StartLine: 9000, EndLine: 9001},
		{ID: "app/gone.go::Gone", Name: "Gone", Kind: graph.KindFunction, FilePath: "app/gone.go", StartLine: 1, EndLine: 2},
		{ID: "app/same.go::Same", Name: "Same", Kind: graph.KindFunction, FilePath: "app/same.go", StartLine: 1, EndLine: 2},
	} {
		g.AddNode(n)
	}
	diff := WholeFileDiff([]FileChange{
		{Path: "new.go", Kind: FileAdded, Untracked: true},
		{Path: "gone.go", Kind: FileDeleted},
		{Path: "a.go", Kind: FileModified},
	})
	require.Equal(t, []string{"a.go", "gone.go", "new.go"}, diff.ChangedFiles)

	joined, unjoined, err := JoinDiffSymbolsPartialContext(t.Context(), g, "app", diff)
	require.NoError(t, err)
	require.Empty(t, unjoined)
	require.Empty(t, joined.Hunks)
	require.Equal(t, diff.ChangedFiles, joined.ChangedFiles)
	var ids []string
	for _, symbol := range joined.ChangedSymbols {
		ids = append(ids, symbol.ID)
	}
	require.ElementsMatch(t, []string{"app/a.go::First", "app/a.go::Last", "app/gone.go::Gone"}, ids)
}
