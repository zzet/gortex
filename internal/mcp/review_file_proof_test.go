//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"fmt"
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
	for _, tc := range []struct {
		name, path, line, lang string
		kind                   graph.NodeKind
		indexed, stale         bool
		want                   review.CheckState
		mapped                 int
	}{
		{"matching", "src/new.rs", "fn new_fn() {}", "rust", graph.KindFunction, true, false, review.CheckRan, 1},
		{"different version", "src/new.rs", "fn new_fn() {}", "rust", graph.KindFunction, true, true, review.CheckSkipped, 0},
		{"new to index", "src/new.rs", "fn new_fn() {}", "rust", graph.KindFunction, false, false, review.CheckNotApplicable, 0},
		{"matching indexed manifest", "Cargo.toml", "version = '1.2.3'", "toml", graph.KindVariable, true, false, review.CheckRan, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := "repo/" + tc.path
			diff := fmt.Sprintf("diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1 @@\n+%s\n", tc.path, tc.path, tc.path, tc.line)
			g := graph.New()
			if tc.indexed {
				proof := newReviewVersionedSpans(0, "repo", tc.path, []byte(tc.line+"\n"), nil)
				if tc.stale {
					proof.hash = "not the post-image"
				}
				g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, RepoPrefix: "repo", Language: tc.lang, StartLine: 1, EndLine: 1})
				g.AddNode(&graph.Node{ID: file + "::item", Name: "item", Kind: tc.kind, FilePath: file, RepoPrefix: "repo", Language: tc.lang, StartLine: 1, EndLine: 1})
				require.NoError(t, g.SetFileMetas("repo", []graph.FileMetaRow{{FilePath: file, ContentHash: proof.hash, Size: proof.size}}))
			}
			s := &Server{graph: g, contractAnalysisRuntime: &ContractAnalysisRuntime{}}
			prep, err := s.preparePastedDiffChangeset(t.Context(), reviewChangesetOpts{repoPrefix: "repo", diffText: diff, needImpact: true}, true, false)
			require.NoError(t, err)
			require.Len(t, prep.diff.ChangedSymbols, tc.mapped)
			require.Equal(t, tc.want, prep.checks.Impact.Status)
		})
	}
}
