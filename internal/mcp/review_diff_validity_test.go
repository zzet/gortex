package mcp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/review"
)

func TestReviewDiff_MalformedPatchValidity(t *testing.T) {
	srv := critiqueTestServer(t)

	rejected := map[string]string{
		"invalid_hunk_header": "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n" +
			"@@ -bad +1,2 @@\n func F(v any) {\n+\ts := v.(string)\n",
		"zero_hunk_modified_with_file_headers": "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n",
		"zero_hunk_modified_bare":              "diff --git a/a.go b/a.go\n",
		"short_added_file": "diff --git a/pkg/n.go b/pkg/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/pkg/n.go\n" +
			"@@ -0,0 +1,6 @@\n+package pkg\n+\n+func F() {}\n+var X = 1\n",
		"over_count_added_file": "diff --git a/pkg/n.go b/pkg/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/pkg/n.go\n" +
			"@@ -0,0 +1,2 @@\n+package pkg\n+func F(v any) {\n+}\n+var s = func(v any) string { s := v.(string); return s }\n",
		"headerless_body_after_blank": "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n" +
			"@@ -1 +1 @@\n-package a\n+package pkg\n\n+\ts := v.(string)\n",
		"combined_merge_diff": "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n" +
			"@@@ -1,1 -1,1 +1,2 @@@\n  package pkg\n++\ts := v.(string)\n",
	}
	for name, diff := range rejected {
		t.Run(name, func(t *testing.T) {
			res := callReview(t, srv, map[string]any{"diff": diff})
			require.True(t, res.IsError, "malformed patch must be rejected, got: %s", toolText(res))
			require.Contains(t, toolText(res), "invalid unified diff")

			pack := callReviewPack(t, srv, map[string]any{"diff": diff})
			require.True(t, pack.IsError, "review_pack must reject it too: %s", toolText(pack))
		})
	}

	t.Run("valid_mode_only_approves", func(t *testing.T) {
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{
			"diff": "diff --git a/pkg/a.go b/pkg/a.go\nold mode 100644\nnew mode 100755\n",
		}))
		require.Equal(t, "APPROVE", out.Verdict)
		require.Equal(t, review.CheckNotApplicable, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckNotApplicable, out.Checks.Impact.Status)
	})

	t.Run("valid_quoted_non_ascii_binary_accepted", func(t *testing.T) {
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{
			"diff": "diff --git \"a/caf\\303\\251.png\" \"b/caf\\303\\251.png\"\nindex 1111111..2222222 100644\n" +
				"Binary files \"a/caf\\303\\251.png\" and \"b/caf\\303\\251.png\" differ\n",
		}))
		require.Equal(t, "APPROVE", out.Verdict)
	})

	t.Run("valid_format_patch_with_signature", func(t *testing.T) {
		diff := "From 0123456789abcdef0123456789abcdef01234567 Mon Sep 17 00:00:00 2001\n" +
			"From: Dev <dev@example.com>\nSubject: [PATCH] widen\n\n---\n pkg/w.go | 6 ++++++\n\n" +
			"diff --git a/pkg/w.go b/pkg/w.go\nnew file mode 100644\n--- /dev/null\n+++ b/pkg/w.go\n" +
			"@@ -0,0 +1,6 @@\n+package pkg\n+\n+func Widen(v any) string {\n+\ts := v.(string)\n+\treturn s\n+}\n" +
			"-- \n2.43.0\n"
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": diff}))
		require.Len(t, out.Comments, 1)
		require.Equal(t, "go-unchecked-type-assertion", out.Comments[0].Rule)
	})

	t.Run("copies_are_never_scanned_as_complete_files", func(t *testing.T) {
		full := decodeReviewDiff(t, callReview(t, srv, map[string]any{
			"diff": "diff --git a/pkg/src.go b/pkg/dst.go\nsimilarity index 100%\ncopy from pkg/src.go\ncopy to pkg/dst.go\n",
		}))
		require.Equal(t, "REVIEW", full.Verdict, "a 100%% copy has no contents to scan and must not approve as an empty clean file")
		require.Equal(t, review.CheckSkipped, full.Checks.Rulepack.Status)

		partial := decodeReviewDiff(t, callReview(t, srv, map[string]any{
			"diff": "diff --git a/pkg/src.go b/pkg/dst.go\nsimilarity index 80%\ncopy from pkg/src.go\ncopy to pkg/dst.go\n" +
				"--- a/pkg/src.go\n+++ b/pkg/dst.go\n@@ -1,4 +1,4 @@\n package pkg\n func F(v any) string {\n-\treturn \"\"\n+\ts := v.(string); return s\n }\n",
		}))
		require.Equal(t, review.CheckPartial, partial.Checks.Rulepack.Status, "a partial copy is hunk-only, never Tier 1")
		require.NotEmpty(t, partial.Comments)
	})
}

func TestReviewDiff_HunkOnlyModifiedStart1StaysPartial(t *testing.T) {
	srv := critiqueTestServer(t)

	clean := "diff --git a/pkg/c.go b/pkg/c.go\n--- a/pkg/c.go\n+++ b/pkg/c.go\n" +
		"@@ -1,2 +1,3 @@\n package pkg\n+var Ok = 1\n func F() {}\n"
	outClean := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": clean}))
	require.Equal(t, review.CheckPartial, outClean.Checks.Rulepack.Status, "a cleanly parsed hunk is still only part of the file")
	require.Equal(t, "REVIEW", outClean.Verdict)
	human := review.RenderSummary(&review.ReviewReport{Verdict: review.Verdict(outClean.Verdict), Summary: outClean.Summary, Checks: outClean.Checks}, review.AudienceHuman)
	require.NotContains(t, human, "the deterministic rulepack passed")

	finding := "diff --git a/pkg/f.go b/pkg/f.go\n--- a/pkg/f.go\n+++ b/pkg/f.go\n" +
		"@@ -1,4 +1,5 @@\n package pkg\n func F(v any) string {\n+\ts := v.(string)\n \treturn s\n }\n"
	outFinding := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": finding}))
	require.Equal(t, review.CheckPartial, outFinding.Checks.Rulepack.Status)
	require.Len(t, outFinding.Comments, 1, "findings from the clean Pass-1 parse must be kept")
	require.Equal(t, "go-unchecked-type-assertion", outFinding.Comments[0].Rule)
	require.Equal(t, 3, outFinding.Comments[0].Line)
}

// gitDiffOf returns the `git diff` between two versions of one file.
func gitDiffOf(t *testing.T, rel, pre, post string) string {
	t.Helper()
	dir := initReviewDiffGitRepo(t, map[string]string{rel: pre})
	require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(post), 0o644))
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "diff", "--unified=3")
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	require.NotEmpty(t, out)
	return string(out)
}

// editedSpanFixture has existing findings in Neighbor and NeighborErr, above
// Target, where the edits land.
func editedSpanFixture() string {
	return strings.Join([]string{
		"package pkg",
		"",
		"func Neighbor(v any) string {",
		"\ts := v.(string)",
		"\treturn s",
		"}",
		"",
		"func NeighborErr(err error) error {",
		"\tif err == nil {",
		"\t\treturn err",
		"\t}",
		"\treturn nil",
		"}",
		"",
		"func Target(x int, v any, err error) error {",
		"\ty := x + 1",
		"\t_ = y",
		"\tif err == nil {",
		"\t\treturn err",
		"\t}",
		"\treturn nil",
		"}",
		"",
	}, "\n")
}

func TestReviewDiff_Tier2aAndTier2bEditedSpanParity(t *testing.T) {
	const rel = "pkg/svc.go"
	base := editedSpanFixture()

	cases := []struct {
		name     string
		post     string
		verdict  string   // checked when findings decide it; clean edits only need parity
		comments []string // "rule@line"
	}{
		{
			name: "clean_edit_in_target",
			post: strings.Replace(base, "\ty := x + 1\n", "\ty := x + 2\n", 1),
		},
		{
			name:     "single_line_finding_in_target",
			post:     strings.Replace(base, "\t_ = y\n", "\ts := v.(string)\n", 1),
			verdict:  "REVIEW",
			comments: []string{"go-unchecked-type-assertion@17"},
		},
		{
			name:     "interior_edit_of_multi_line_finding",
			post:     strings.TrimSuffix(base, "\t\treturn err\n\t}\n\treturn nil\n}\n") + "\t\treturn err // still inverted\n\t}\n\treturn nil\n}\n",
			verdict:  "BLOCK",
			comments: []string{"go-inverted-err-check@18"},
		},
		{
			name: "pure_deletion_below_neighbor",
			post: strings.Replace(base, "\treturn s\n}\n\nfunc NeighborErr", "\treturn s\n}\nfunc NeighborErr", 1),
		},
	}

	summarize := func(out reviewDiffOut) []string {
		got := []string{}
		for _, c := range out.Comments {
			require.Equal(t, rel, c.File)
			got = append(got, c.Rule+"@"+itoa(c.Line))
		}
		return got
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NotEqual(t, base, tc.post, "fixture edit must apply")
			patch := gitDiffOf(t, rel, base, tc.post)

			preDir := initReviewDiffGitRepo(t, map[string]string{rel: base})
			preOut := decodeReviewDiff(t, callReview(t, indexedSiblingServer(t, preDir), map[string]any{"diff": patch}))

			postDir := initReviewDiffGitRepo(t, map[string]string{rel: tc.post})
			postOut := decodeReviewDiff(t, callReview(t, indexedSiblingServer(t, postDir), map[string]any{"diff": patch}))

			want := tc.comments
			if want == nil {
				want = []string{}
			}
			require.Equal(t, want, summarize(preOut), "Tier 2a (pre-image on disk)")
			require.Equal(t, want, summarize(postOut), "Tier 2b (post-image on disk)")
			require.Equal(t, preOut.Verdict, postOut.Verdict, "same patch, same verdict")
			if tc.verdict != "" {
				require.Equal(t, tc.verdict, preOut.Verdict)
			}
			require.Equal(t, review.CheckRan, preOut.Checks.Rulepack.Status)
			require.Equal(t, review.CheckRan, postOut.Checks.Rulepack.Status)
			require.Equal(t, preOut.Checks.Impact.Status, postOut.Checks.Impact.Status)
		})
	}
}

// TestReviewDiff_DetectorTruncationReportsPartial lowers the per-detector
// retention limit to one match. The detector keeps Neighbor's existing
// assertion (line 4, outside the edit) and drops the one the patch adds
// (line 17); edited-span filtering then discards the retained match. The
// review must not claim full rulepack coverage with that finding missing.
func TestReviewDiff_DetectorTruncationReportsPartial(t *testing.T) {
	const rel = "pkg/svc.go"
	base := editedSpanFixture()
	post := strings.Replace(base, "\t_ = y\n", "\ts := v.(string)\n", 1)
	require.NotEqual(t, base, post)
	patch := gitDiffOf(t, rel, base, post)

	prev := reviewDetectorMatchLimit
	reviewDetectorMatchLimit = 1
	t.Cleanup(func() { reviewDetectorMatchLimit = prev })

	for name, content := range map[string]string{"tier2a_pre_image": base, "tier2b_post_image": post} {
		t.Run(name, func(t *testing.T) {
			dir := initReviewDiffGitRepo(t, map[string]string{rel: content})
			out := decodeReviewDiff(t, callReview(t, indexedSiblingServer(t, dir), map[string]any{"diff": patch}))
			require.Equal(t, review.CheckPartial, out.Checks.Rulepack.Status, "truncated detector output is not full coverage")
			require.Contains(t, out.Checks.Rulepack.Reason, "match limit")
			require.NotEqual(t, "APPROVE", out.Verdict)
		})
	}
}

// TestReviewDiff_ImpactRequiresIndexedFileVersion pins Tier 2 symbol
// coordinates to the graph version they belong to: the hunks are matched
// against disk, and the graph's symbols are used only when it indexed those
// same bytes. A graph one version ahead or behind would shift Edited onto
// other lines.
func TestReviewDiff_ImpactRequiresIndexedFileVersion(t *testing.T) {
	const rel = "pkg/svc.go"
	base := "package pkg\n\nfunc Top() int {\n\treturn 1\n}\n\nfunc Edited() int {\n\treturn 2\n}\n"
	post := "package pkg\n\nfunc Top() int {\n\treturn 1\n}\n\nfunc Inserted() int {\n\treturn 3\n}\n\nfunc Edited() int {\n\treturn 4\n}\n"
	patch := gitDiffOf(t, rel, base, post)

	cases := []struct {
		name, indexed, onDisk string
		matched               bool
	}{
		{"tier2a_graph_at_pre_image", base, base, true},
		{"tier2b_graph_at_post_image", post, post, true},
		{"tier2a_graph_ahead_of_disk", post, base, false},
		{"tier2b_graph_behind_disk", base, post, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initReviewDiffGitRepo(t, map[string]string{rel: tc.indexed})
			srv := indexedSiblingServer(t, dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(tc.onDisk), 0o644))

			out := decodeReviewPackDiff(t, callReviewPack(t, srv, map[string]any{"diff": patch}))
			require.NotNil(t, out.Checks)
			if tc.matched {
				require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
				require.NotEmpty(t, out.ChangedSymbols)
				return
			}
			require.Equal(t, review.CheckSkipped, out.Checks.Impact.Status, "symbols from another file version are not this diff's impact")
			require.Contains(t, out.Checks.Impact.Reason, "file version")
			require.Empty(t, out.ChangedSymbols, "no symbol may be attributed through another version's coordinates")
			require.Contains(t, out.Summary, "impact analysis skipped", "the summary must not present impact as complete")
		})
	}
}

// TestReviewWorkingTree_ImpactRequiresIndexedFileVersion is the working-tree
// (git diff) counterpart: post-image coordinates are joined only when disk
// still holds the diff's post-image and the graph indexed those bytes.
func TestReviewWorkingTree_ImpactRequiresIndexedFileVersion(t *testing.T) {
	const rel = "pkg/svc.go"
	base := "package pkg\n\nfunc Top() int {\n\treturn 1\n}\n\nfunc Edited() int {\n\treturn 2\n}\n"
	post := "package pkg\n\nfunc Top() int {\n\treturn 1\n}\n\nfunc Inserted() int {\n\treturn 3\n}\n\nfunc Edited() int {\n\treturn 4\n}\n"

	for name, indexAfterEdit := range map[string]bool{"graph_at_working_copy": true, "graph_behind_working_copy": false} {
		t.Run(name, func(t *testing.T) {
			dir := initReviewDiffGitRepo(t, map[string]string{rel: base})
			write := func() {
				require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(post), 0o644))
			}
			var srv *Server
			if indexAfterEdit {
				write()
				srv = indexedSiblingServer(t, dir)
			} else {
				srv = indexedSiblingServer(t, dir)
				write()
			}

			out := decodeReviewPackDiff(t, callReviewPack(t, srv, map[string]any{}))
			require.NotNil(t, out.Checks)
			if indexAfterEdit {
				require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
				require.NotEmpty(t, out.ChangedSymbols)
				return
			}
			require.Equal(t, review.CheckSkipped, out.Checks.Impact.Status, "a graph behind the working copy has other coordinates")
			require.Contains(t, out.Checks.Impact.Reason, "file version")
			require.Empty(t, out.ChangedSymbols)
		})
	}
}

// TestReviewWorkingTree_ReadFileRefusesRewrittenSource checks the working-tree
// reread returns only the bytes the review itself read.
func TestReviewWorkingTree_ReadFileRefusesRewrittenSource(t *testing.T) {
	const rel = "pkg/svc.go"
	base := editedSpanFixture()
	post := strings.Replace(base, "\t_ = y\n", "\t_ = y + 1\n", 1)
	dir := initReviewDiffGitRepo(t, map[string]string{rel: base})
	require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(post), 0o644))
	srv := indexedSiblingServer(t, dir)

	prep, err := srv.prepareOnDiskChangeset(t.Context(), reviewChangesetOpts{
		repoRoot:       dir,
		scope:          "unstaged",
		needImpact:     true,
		needChangeView: true,
	}, true, true)
	require.NoError(t, err)
	data, ok := prep.changeView.ReadFile(rel)
	require.True(t, ok)
	require.Equal(t, post, string(data))

	require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(post+"\nfunc Later() {}\n"), 0o644))
	_, ok = prep.changeView.ReadFile(rel)
	require.False(t, ok, "a rewrite after the review read it is not the source the findings describe")
}

// TestReview_ReleasesSourcesBetweenBatches reviews more changed files than
// one rulepack batch holds, on the working-tree and the pasted-diff path.
// Each file must be read once, and no file's bytes may outlive its batch:
// when a batch flushes, at most the file that triggered the flush is still
// reachable. Version proofs must survive the release, so impact still runs
// and the reread check still works.
func TestReview_ReleasesSourcesBetweenBatches(t *testing.T) {
	const n = 7
	base := make(map[string]string, n)
	post := make(map[string]string, n)
	var pasted strings.Builder
	for i := range n {
		rel := fmt.Sprintf("pkg/f%d.go", i)
		body := fmt.Sprintf("package pkg\n\nfunc F%d(x int) int {\n\ty := x\n\treturn y\n}\n%s", i, strings.Repeat("// padding line\n", 40))
		base[rel] = body
		post[rel] = strings.Replace(body, "\ty := x\n", "\ty := x + 1\n", 1)
		pasted.WriteString(gitDiffOf(t, rel, body, post[rel]))
	}
	total := 0
	for _, body := range post {
		total += len(body)
	}
	origCap := reviewBatchCapBytes
	reviewBatchCapBytes = 2*len(post["pkg/f0.go"]) + 1 // two files per batch
	t.Cleanup(func() { reviewBatchCapBytes = origCap })
	require.Greater(t, total, 3*reviewBatchCapBytes, "the diff must span several batches")

	prepare := map[string]func(t *testing.T) (string, func() (*preparedChangeset, error)){
		"working_tree": func(t *testing.T) (string, func() (*preparedChangeset, error)) {
			dir := initReviewDiffGitRepo(t, base)
			for rel, body := range post {
				require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(body), 0o644))
			}
			srv := indexedSiblingServer(t, dir)
			return dir, func() (*preparedChangeset, error) {
				return srv.prepareOnDiskChangeset(t.Context(), reviewChangesetOpts{
					repoRoot: dir, scope: "unstaged", needImpact: true, needChangeView: true,
				}, true, true)
			}
		},
		"pasted_diff": func(t *testing.T) (string, func() (*preparedChangeset, error)) {
			dir := initReviewDiffGitRepo(t, post)
			srv := indexedSiblingServer(t, dir)
			return dir, func() (*preparedChangeset, error) {
				return srv.preparePastedDiffChangeset(t.Context(), reviewChangesetOpts{
					repoRoot: dir, diffText: pasted.String(), diffProvided: true, needImpact: true, needChangeView: true,
				}, true, true)
			}
		},
	}
	for name, setup := range prepare {
		t.Run(name, func(t *testing.T) {
			dir, run := setup(t)

			reads := make(map[string]int)
			var held []weak.Pointer[byte]
			reachable := func() int {
				runtime.GC()
				c := 0
				for _, w := range held {
					if w.Value() != nil {
						c++
					}
				}
				return c
			}
			flushes, maxReachable := 0, 0
			reviewDiskReadHook = func(rel string, data []byte) {
				reads[rel]++
				if len(data) > 0 {
					held = append(held, weak.Make(&data[0]))
				}
			}
			reviewBatchFlushedHook = func() {
				flushes++
				maxReachable = max(maxReachable, reachable())
			}
			t.Cleanup(func() { reviewDiskReadHook, reviewBatchFlushedHook = nil, nil })

			prep, err := run()
			reviewDiskReadHook, reviewBatchFlushedHook = nil, nil
			require.NoError(t, err)

			require.GreaterOrEqual(t, flushes, 4)
			for rel := range post {
				require.Equal(t, 1, reads[rel], "%s is read once", rel)
			}
			require.LessOrEqual(t, maxReachable, 1, "a flushed batch keeps no earlier file's bytes reachable")
			require.Zero(t, reachable(), "the prepared changeset keeps no file's bytes")

			require.Equal(t, review.CheckRan, prep.checks.Rulepack.Status, prep.checks.Rulepack.Reason)
			require.Equal(t, review.CheckRan, prep.checks.Impact.Status, prep.checks.Impact.Reason)
			names := make(map[string]bool)
			for _, cs := range prep.diff.ChangedSymbols {
				names[cs.Name] = true
			}
			for i := range n {
				require.True(t, names[fmt.Sprintf("F%d", i)], "F%d is a changed symbol", i)
			}

			data, ok := prep.changeView.ReadFile("pkg/f0.go")
			require.True(t, ok)
			require.Equal(t, post["pkg/f0.go"], string(data))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg", "f0.go"), []byte(post["pkg/f0.go"]+"\nfunc Later() {}\n"), 0o644))
			_, ok = prep.changeView.ReadFile("pkg/f0.go")
			require.False(t, ok, "the digest outlives the released bytes")
		})
	}
}

// TestReviewDiff_ReadFileRefusesRewrittenPostImage checks that a reread of a
// Tier 2b file returns only the bytes Step A verified against the hunks.
func TestReviewDiff_ReadFileRefusesRewrittenPostImage(t *testing.T) {
	const rel = "pkg/svc.go"
	base := editedSpanFixture()
	post := strings.Replace(base, "\t_ = y\n", "\t_ = y + 1\n", 1)
	require.NotEqual(t, base, post)
	dir := initReviewDiffGitRepo(t, map[string]string{rel: post})
	srv := indexedSiblingServer(t, dir)

	prep, err := srv.preparePastedDiffChangeset(t.Context(), reviewChangesetOpts{
		repoRoot:       dir,
		diffText:       gitDiffOf(t, rel, base, post),
		diffProvided:   true,
		needChangeView: true,
	}, true, true)
	require.NoError(t, err)
	data, ok := prep.changeView.ReadFile(rel)
	require.True(t, ok, "the verified post-image is readable")
	require.Equal(t, post, string(data))

	require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(post+"\nfunc Later() {}\n"), 0o644))
	_, ok = prep.changeView.ReadFile(rel)
	require.False(t, ok, "a rewrite after verification is not the source the findings describe")
}

// TestOpenReviewDiskConfine_BindsToTrustedRoot drives openReviewDiskConfine
// with authorities that report what a racing caller could make resolution
// observe, and checks the open refuses anything but the named directory
// beneath the trusted root.
func TestOpenReviewDiskConfine_BindsToTrustedRoot(t *testing.T) {
	trusted, err := pathguard.EvalLinks(t.TempDir())
	require.NoError(t, err)
	dirA := filepath.Join(trusted, "a")
	dirB := filepath.Join(trusted, "b")
	for dir, body := range map[string]string{dirA: "package a\n", dirB: "package b\n"} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "x.go"), []byte(body), 0o644))
	}
	authorize := func(trustedRoot, canonical string) reviewRootAuthority {
		return func(string) (string, string, error) { return trustedRoot, canonical, nil }
	}

	t.Run("named_directory_beneath_trusted_root", func(t *testing.T) {
		conf, err := openReviewDiskConfine(dirA, authorize(trusted, dirA))
		require.NoError(t, err)
		defer conf.Close()
		data, err := conf.readRegularBoundedWithinRoot("x.go")
		require.NoError(t, err)
		require.Equal(t, "package a\n", string(data))
	})

	t.Run("identity_mismatch_refused", func(t *testing.T) {
		// Resolution authorized b, but the caller named a: the descriptor
		// opened beneath the trusted root is not the requested directory.
		_, err := openReviewDiskConfine(dirA, authorize(trusted, dirB))
		require.ErrorIs(t, err, errReviewRootIdentityMismatch)
		require.ErrorIs(t, err, errPhysicalFileMoved)
	})

	t.Run("authorized_location_outside_trusted_root_refused", func(t *testing.T) {
		_, err := openReviewDiskConfine(dirB, authorize(dirA, dirB))
		require.ErrorIs(t, err, errPathEscape)
	})

	t.Run("link_swapped_in_beneath_trusted_root_refused", func(t *testing.T) {
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "x.go"), []byte("package secret\n"), 0o644))
		link := filepath.Join(trusted, "swapped")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// Resolution saw a plain directory at "swapped"; a link to outside
		// the trusted root now stands there. The descriptor walk refuses it.
		_, err := openReviewDiskConfine(link, authorize(trusted, link))
		require.Error(t, err)
	})
}

func TestReviewRulepackTargets_RootedSingleReadAndTSXSharing(t *testing.T) {
	// Full language registry: the prefixed review helper only registers Go.
	dir := initReviewDiffGitRepo(t, map[string]string{
		"web/app.tsx":   "export function App(props: any) {\n  return <div>{props.x}</div>;\n}\n",
		"pkg/widget.go": reviewRulepackFixture,
	})
	srv := indexedSiblingServer(t, dir)

	var groups [][]astquery.Target
	err := srv.collectReviewRulepackTargets(context.Background(),
		[]string{"web/app.tsx", "pkg/widget.go"}, analysis.RepoRelativePath, "", nil,
		map[string]bool{"typescript": true, "tsx": true},
		func(group []astquery.Target, dataBytes int) error {
			require.Equal(t, len(group[0].Source), dataBytes, "a file's bytes are counted once")
			groups = append(groups, group)
			return nil
		})
	require.NoError(t, err)
	require.Len(t, groups, 1, "the Go file is not a requested language and must be skipped before any read")
	g := groups[0]
	require.Len(t, g, 2)
	require.Equal(t, "typescript", g[0].Language)
	require.Equal(t, "tsx", g[1].Language)
	for _, tg := range g {
		require.Nil(t, tg.Confine, "targets carry their bytes; nothing reopens the path")
		require.NotEmpty(t, tg.Source)
	}
	require.Same(t, &g[0].Source[0], &g[1].Source[0], "both grammars share one read")
}

func TestReviewRulepackMatches_RefusesFileSwappedForOutsideSymlink(t *testing.T) {
	srv, prefix := setupPrefixedReviewServer(t, map[string]string{
		"pkg/widget.go": reviewRulepackFixture,
		"pkg/swap.go":   "package pkg\n",
	})
	require.NotEmpty(t, srv.reviewRulepackMatches(context.Background(), []string{"pkg/widget.go"}, analysis.RepoRelativePath, prefix, nil),
		"regular changed Go files must still be scanned")

	outside := filepath.Join(t.TempDir(), "secret.go")
	require.NoError(t, os.WriteFile(outside, []byte(reviewRulepackFixture), 0o644))

	var swapAbs string
	for _, n := range srv.graph.AllNodes() {
		if n != nil && strings.HasSuffix(filepath.ToSlash(n.FilePath), "pkg/swap.go") {
			abs, err := srv.resolveNodePath(context.Background(), n)
			require.NoError(t, err)
			swapAbs = abs
			break
		}
	}
	require.NotEmpty(t, swapAbs)
	require.NoError(t, os.Remove(swapAbs))
	if err := os.Symlink(outside, swapAbs); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.Empty(t, srv.reviewRulepackMatches(context.Background(), []string{"pkg/swap.go"}, analysis.RepoRelativePath, prefix, nil),
		"a changed file replaced by a link out of the repository must not be read")
}
