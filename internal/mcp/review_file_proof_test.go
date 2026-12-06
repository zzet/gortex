package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/review"
)

func TestReviewFileProofThroughContractReader(t *testing.T) {
	ctx := t.Context()
	g := graph.New()
	s := &Server{graph: g, contractAnalysisRuntime: &ContractAnalysisRuntime{}}
	const path = "repo/src/lib.rs"
	proof := newReviewVersionedSpans(0, "repo", "src/lib.rs", []byte("fn item() {}\n"), nil)
	require.NoError(t, g.SetFileMetas("repo", []graph.FileMetaRow{{FilePath: path, ContentHash: proof.hash, Size: proof.size}}))
	files := []reviewVersionedSpans{proof}
	base, ok := readReviewIndexedVersions(ctx, g, "repo", files)
	require.True(t, ok)
	require.True(t, reviewIndexedVersionMatches(base, "repo", proof))
	picked, ok := readReviewIndexedVersions(ctx, s.readerFor(ctx), "repo", files)
	require.True(t, ok, "the selected review reader must retain checked file versions")
	require.Equal(t, base, picked)
	proof.hash = "different bytes"
	require.False(t, reviewIndexedVersionMatches(picked, "repo", proof))
}

func TestReviewPastedAddedFileUsesOnlyProvenIndexedBytes(t *testing.T) {
	const file = "repo/src/new.rs"
	const text = "fn new_fn() {}\n"
	const diff = "diff --git a/src/new.rs b/src/new.rs\nnew file mode 100644\n--- /dev/null\n+++ b/src/new.rs\n@@ -0,0 +1 @@\n+fn new_fn() {}\n"
	proof := newReviewVersionedSpans(0, "repo", "src/new.rs", []byte(text), nil)
	for _, tc := range []struct {
		name, hash string
		indexed    bool
		want       review.CheckState
		mapped     int
	}{
		{"matching", proof.hash, true, review.CheckRan, 1},
		{"different version", "not the post-image", true, review.CheckSkipped, 0},
		{"new to index", "", false, review.CheckNotApplicable, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			if tc.indexed {
				g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, RepoPrefix: "repo", Language: "rust", StartLine: 1, EndLine: 1})
				g.AddNode(&graph.Node{ID: file + "::new_fn", Name: "new_fn", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "rust", StartLine: 1, EndLine: 1})
				require.NoError(t, g.SetFileMetas("repo", []graph.FileMetaRow{{FilePath: file, ContentHash: tc.hash, Size: proof.size}}))
			}
			s := &Server{graph: g, contractAnalysisRuntime: &ContractAnalysisRuntime{}}
			prep, err := s.preparePastedDiffChangeset(t.Context(), reviewChangesetOpts{repoPrefix: "repo", diffText: diff, needImpact: true}, true, false)
			require.NoError(t, err)
			require.Len(t, prep.diff.ChangedSymbols, tc.mapped)
			require.Equal(t, tc.want, prep.checks.Impact.Status)
		})
	}
}
