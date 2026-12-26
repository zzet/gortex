//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/review"
)

// TestRawFileDiff_GitFailureSurfaces proves a failing `git diff` (here: a base
// ref that does not exist, so git exits non-zero with empty stdout) is returned
// as an error rather than read as "this file did not change".
func TestRawFileDiff_GitFailureSurfaces(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"pkg/a.go": "package pkg\n"})
	srv := indexedSiblingServer(t, dir)

	raw, err := srv.rawFileDiff(t.Context(), dir, "compare", "no-such-base-ref", "pkg/a.go")
	require.Error(t, err, "a failed git diff must not look like an empty diff")
	require.Empty(t, raw)
	require.Contains(t, err.Error(), "pkg/a.go")

	// An unchanged path is still a clean empty diff: git exits 0 with no output.
	raw, err = srv.rawFileDiff(t.Context(), dir, "compare", "base-ref", "pkg/a.go")
	require.NoError(t, err)
	require.Empty(t, raw)
}

// TestChangesetRawDiff_GitFailureSurfaces is the changeset-wide twin of
// TestRawFileDiff_GitFailureSurfaces.
func TestChangesetRawDiff_GitFailureSurfaces(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"pkg/a.go": "package pkg\n"})
	srv := indexedSiblingServer(t, dir)

	raw, err := srv.changesetRawDiff(t.Context(), dir, "compare", "no-such-base-ref")
	require.Error(t, err, "a failed changeset git diff must not look like an empty diff")
	require.Empty(t, raw)

	raw, err = srv.changesetRawDiff(t.Context(), dir, "compare", "base-ref")
	require.NoError(t, err)
	require.Empty(t, raw)
}

// TestCritiqueReview_BadBaseRefErrors proves critique_review no longer runs
// silently without the diff when git fails: it returns a tool error.
func TestCritiqueReview_BadBaseRefErrors(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"pkg/a.go": "package pkg\n"})
	srv := indexedSiblingServer(t, dir)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) { return "[]", nil }
	}
	t.Cleanup(func() { srv.critiqueLLMGenOverride = nil })

	res := callToolByName(t, srv, t.Context(), "critique_review", map[string]any{
		"findings": critiqueFindingsJSON,
		"base":     "no-such-base-ref",
	})
	require.True(t, res.IsError, "critique_review must not swallow a failed changeset diff")
	require.Contains(t, toolText(res), "git diff of the changeset failed")
}
