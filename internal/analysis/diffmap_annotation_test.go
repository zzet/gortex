package analysis

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestDiffAnnotationMapsToUseSiteOwner(t *testing.T) {
	g := graph.New()
	const annotationID = "repo/annotation::rust::Debug"
	const file = "repo/src/model.rs"
	g.AddNode(&graph.Node{ID: annotationID, Kind: graph.KindType, FilePath: file, StartLine: 3, EndLine: 3,
		Meta: map[string]any{"kind": "annotation", "synthetic": true}})
	for _, site := range []struct {
		id, file string
		line     int
	}{
		{"first", file, 3}, {"second", file, 8}, {"foreign", "repo/src/other.rs", 3},
	} {
		g.AddNode(&graph.Node{ID: site.id, Kind: graph.KindType, FilePath: site.file, StartLine: site.line + 1, EndLine: site.line + 2})
		g.AddEdge(&graph.Edge{From: site.id, To: annotationID, Kind: graph.EdgeAnnotated, FilePath: site.file, Line: site.line})
	}
	g.AddNode(&graph.Node{ID: "actual-declaration", Kind: graph.KindType, FilePath: file, StartLine: 12, EndLine: 12,
		Meta: map[string]any{"kind": "annotation"}})

	for _, tc := range []struct {
		name  string
		hunks []DiffHunk
		files []FileChange
		want  []string
	}{
		{name: "first use only", hunks: []DiffHunk{{FilePath: "src/model.rs", StartLine: 3, EndLine: 3}}, want: []string{"first"}},
		{name: "repeated use", hunks: []DiffHunk{{FilePath: "src/model.rs", StartLine: 8, EndLine: 8}}, want: []string{"second"}},
		{name: "use outside index node's file", hunks: []DiffHunk{{FilePath: "src/other.rs", StartLine: 3, EndLine: 3}}, want: []string{"foreign"}},
		{name: "owner and use deduped", hunks: []DiffHunk{{FilePath: "src/model.rs", StartLine: 3, EndLine: 5}}, want: []string{"first"}},
		{name: "actual declaration", hunks: []DiffHunk{{FilePath: "src/model.rs", StartLine: 12, EndLine: 12}}, want: []string{"actual-declaration"}},
		{name: "deleted file", files: []FileChange{{Path: "src/model.rs", Kind: FileDeleted}}, want: []string{"first", "second", "actual-declaration"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diff := joinHunksToSymbols(g, "repo", tc.hunks, tc.files)
			var ids []string
			for _, n := range diff.ChangedSymbols {
				ids = append(ids, n.ID)
			}
			require.ElementsMatch(t, tc.want, ids)
			wantFile := "src/model.rs"
			if len(tc.hunks) > 0 {
				wantFile = tc.hunks[0].FilePath
			}
			require.Equal(t, []string{wantFile}, diff.ChangedFiles)
			for _, n := range diff.ChangedSymbols {
				require.Equal(t, "repo/"+wantFile, n.FilePath)
			}
		})
	}
	require.Len(t, g.GetInEdges(annotationID), 3, "shared annotation remains available for usage queries")
}

func TestDiffMultilineRustAnnotationMapsArgumentOnlyHunkToOwner(t *testing.T) {
	const file = "model.rs"
	before := `#[cfg_attr(
    feature = "old",
    derive(Debug),
)]
struct First;

#[derive(Debug)]
struct Second;
`
	after := strings.Replace(before, "\"old\"", "\"new\"", 1)
	dir := t.TempDir()
	gitIn(t, dir, "init")
	path := filepath.Join(dir, file)
	require.NoError(t, os.WriteFile(path, []byte(before), 0o644))
	gitIn(t, dir, "add", file)
	require.NoError(t, os.WriteFile(path, []byte(after), 0o644))

	extracted, err := languages.NewRustExtractor().Extract(file, []byte(after))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(extracted.Nodes, extracted.Edges)
	diff, err := MapGitDiff(g, dir, "", "unstaged", "")
	require.NoError(t, err)
	require.Len(t, diff.Hunks, 1)
	require.Equal(t, 2, diff.Hunks[0].StartLine)
	require.Equal(t, 2, diff.Hunks[0].EndLine)
	require.Len(t, diff.ChangedSymbols, 1)
	require.Equal(t, "model.rs::First", diff.ChangedSymbols[0].ID)
}
