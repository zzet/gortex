package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/llm"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/review"
	"github.com/zzet/gortex/internal/search"
)

type reviewDiffOut struct {
	Verdict  string               `json:"verdict"`
	Summary  string               `json:"summary"`
	Total    int                  `json:"total"`
	Checks   *review.ReviewChecks `json:"checks"`
	Comments []struct {
		File     string `json:"file"`
		Line     int    `json:"line"`
		Severity string `json:"severity"`
		Message  string `json:"message"`
		Rule     string `json:"rule"`
		Category string `json:"category"`
		Source   string `json:"source"`
	} `json:"comments"`
	FileRisk []review.FileRisk `json:"file_risk"`
}

func callReviewCtx(t *testing.T, ctx context.Context, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "review"
	req.Params.Arguments = args
	res, err := srv.handleReview(ctx, req)
	require.NoError(t, err)
	return res
}

func decodeReviewDiff(t *testing.T, res *mcplib.CallToolResult) reviewDiffOut {
	t.Helper()
	require.False(t, res.IsError, "review errored: %s", toolText(res))
	var out reviewDiffOut
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
	return out
}

func callReviewPackCtx(t *testing.T, ctx context.Context, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "review_pack"
	req.Params.Arguments = args
	res, err := srv.handleReviewPack(ctx, req)
	require.NoError(t, err)
	return res
}

type reviewPackDiffOut struct {
	Verdict        string               `json:"verdict"`
	Summary        string               `json:"summary"`
	Total          int                  `json:"total"`
	Checks         *review.ReviewChecks `json:"checks"`
	ChangedSymbols []classifiedSymbol   `json:"changed_symbols"`
	FileRisk       []review.FileRisk    `json:"file_risk"`
	Findings       []inlineComment      `json:"findings"`
	Pack           *review.ReviewPack   `json:"pack"`
}

func decodeReviewPackDiff(t *testing.T, res *mcplib.CallToolResult) reviewPackDiffOut {
	t.Helper()
	require.False(t, res.IsError, "review_pack errored: %s", toolText(res))
	var out reviewPackDiffOut
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
	return out
}

func initReviewDiffGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	runGitT(t, dir, "init", "-b", "main")
	runGitT(t, dir, "config", "user.email", "t@t")
	runGitT(t, dir, "config", "user.name", "t")
	runGitT(t, dir, "config", "diff.mnemonicPrefix", "false")
	runGitT(t, dir, "config", "diff.noprefix", "false")
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(content), 0o644))
	}
	runGitT(t, dir, "add", ".")
	runGitT(t, dir, "commit", "-m", "base")
	runGitT(t, dir, "tag", "base-ref")
	return dir
}

func TestReviewDiff_ReproFixtureTiersAndSingleParse(t *testing.T) {
	t.Run("brand_new_file_single_parse_repro", func(t *testing.T) {
		srv := critiqueTestServer(t)
		diff := strings.Join([]string{
			"diff --git a/pkg/widen.go b/pkg/widen.go",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/pkg/widen.go",
			"@@ -0,0 +1,6 @@",
			"+package pkg",
			"+",
			"+func Widen(v any) string {",
			"+\ts := v.(string)",
			"+\treturn s",
			"+}",
			"",
		}, "\n")

		before := parser.ParseCount()
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": diff}))
		after := parser.ParseCount()

		require.Equal(t, uint64(1), after-before, "4 Go review rules over 1 brand-new Go file must parse exactly once")
		require.Equal(t, "REVIEW", out.Verdict)
		require.NotNil(t, out.Checks)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, 1, out.Checks.Rulepack.FilesChecked)
		require.Equal(t, review.CheckNotApplicable, out.Checks.Impact.Status)
		require.Len(t, out.Comments, 1)
		require.Equal(t, "go-unchecked-type-assertion", out.Comments[0].Rule)
		require.Equal(t, "pkg/widen.go", out.Comments[0].File)
		require.Equal(t, 4, out.Comments[0].Line)
	})

	t.Run("empty_new_go_file_counts_as_ran", func(t *testing.T) {
		srv := critiqueTestServer(t)
		diff := "diff --git a/pkg/empty.go b/pkg/empty.go\nnew file mode 100644\nindex 0000000..e69de29\n"
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": diff}))
		require.Equal(t, "APPROVE", out.Verdict)
		require.NotNil(t, out.Checks)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, 1, out.Checks.Rulepack.FilesChecked)
	})

	t.Run("tier2a_unapplied_patch_and_pure_deletion_context_safety", func(t *testing.T) {
		baseSrc := strings.Join([]string{
			"package pkg",
			"",
			"func Neighbor(v any) string {",
			"\ts := v.(string)", // pre-existing unchecked assertion in untouched neighbor!
			"\treturn s",
			"}",
			"",
			"func Target(v any) string {",
			"\tkeep := \"ok\"",
			"\tunused := \"bye\"",
			"\t_ = unused",
			"\treturn keep",
			"}",
			"",
		}, "\n")
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/svc.go": baseSrc})
		srv := indexedSiblingServer(t, dir)

		// Unapplied patch adding unchecked assertion in Target.
		unappliedAdd := strings.Join([]string{
			"diff --git a/pkg/svc.go b/pkg/svc.go",
			"--- a/pkg/svc.go",
			"+++ b/pkg/svc.go",
			"@@ -8,6 +8,7 @@ func Neighbor(v any) string {",
			" func Target(v any) string {",
			" \tkeep := \"ok\"",
			" \tunused := \"bye\"",
			"+\ts := v.(string)",
			" \t_ = unused",
			"-\treturn keep",
			"+\treturn s",
			" }",
			"",
		}, "\n")
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": unappliedAdd}))
		require.Equal(t, "REVIEW", out.Verdict)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
		require.Len(t, out.Comments, 1, "only the newly added line in Target must be flagged, NOT untouched Neighbor")
		require.Equal(t, 11, out.Comments[0].Line)

		// Pure deletion immediately below Neighbor: -U3 context includes Neighbor's
		// `s := v.(string)`, which must NOT be flagged AND Neighbor must NOT be pulled into impact!
		pureDel := strings.Join([]string{
			"diff --git a/pkg/svc.go b/pkg/svc.go",
			"--- a/pkg/svc.go",
			"+++ b/pkg/svc.go",
			"@@ -4,7 +4,6 @@ func Neighbor(v any) string {",
			" \ts := v.(string)",
			" \treturn s",
			" }",
			"-",
			" func Target(v any) string {",
			" \tkeep := \"ok\"",
			" \tunused := \"bye\"",
			"",
		}, "\n")
		outDel := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": pureDel}))
		require.Equal(t, "APPROVE", outDel.Verdict)
		require.Empty(t, outDel.Comments, "pure deletion must not flag untouched -U3 context line")
		require.Equal(t, review.CheckRan, outDel.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, outDel.Checks.Impact.Status)
	})

	t.Run("tier2b_already_applied_and_u0_pure_insert_no_double_insert", func(t *testing.T) {
		afterSrc := "package pkg\n\nfunc Widen(v any) string {\n\ts := v.(string)\n\treturn s\n}\n"
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/w.go": afterSrc})
		srv := indexedSiblingServer(t, dir)

		// Patch matching post-change disk (Tier 2b).
		appliedDiff := strings.Join([]string{
			"diff --git a/pkg/w.go b/pkg/w.go",
			"--- a/pkg/w.go",
			"+++ b/pkg/w.go",
			"@@ -3,3 +3,4 @@ package pkg",
			" func Widen(v any) string {",
			"+\ts := v.(string)",
			" \treturn s",
			" }",
			"",
		}, "\n")
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": appliedDiff}))
		require.Equal(t, "REVIEW", out.Verdict)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
		require.Len(t, out.Comments, 1)
		require.Equal(t, 4, out.Comments[0].Line)

		// -U0 pure insertion already present on disk: Tier 2b must win over Tier 2a
		// so `s := v.(string)` is NOT double-inserted!
		u0Applied := strings.Join([]string{
			"diff --git a/pkg/w.go b/pkg/w.go",
			"--- a/pkg/w.go",
			"+++ b/pkg/w.go",
			"@@ -3,0 +4,1 @@",
			"+\ts := v.(string)",
			"",
		}, "\n")
		outU0 := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": u0Applied}))
		require.Len(t, outU0.Comments, 1, "-U0 pure insert already on disk must not double-insert")
		require.Equal(t, review.CheckRan, outU0.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, outU0.Checks.Impact.Status)
	})

	t.Run("renames_mode_only_trailing_blank_and_plain_diff_u", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/old.go":      "package pkg\n\nfunc Old(v any) string {\n\treturn \"\"\n}\n",
			"pkg/old_test.go": "package pkg\n\nfunc TestOld() {}\n",
			"web/old.ts":      "export function oldFn() { return 1; }\n",
		})
		srv := indexedSiblingServer(t, dir)

		// Pre-reindex unapplied rename with edits (Go + _test.go + .ts).
		renDiff := strings.Join([]string{
			"diff --git a/pkg/old.go b/pkg/new.go",
			"similarity index 70%",
			"rename from pkg/old.go",
			"rename to pkg/new.go",
			"--- a/pkg/old.go",
			"+++ b/pkg/new.go",
			"@@ -3,3 +3,4 @@ package pkg",
			" func Old(v any) string {",
			"+\ts := v.(string)",
			"-\treturn \"\"",
			"+\treturn s",
			" }",
			"diff --git a/pkg/old_test.go b/pkg/new_test.go",
			"similarity index 100%",
			"rename from pkg/old_test.go",
			"rename to pkg/new_test.go",
			"diff --git a/web/old.ts b/web/new.ts",
			"similarity index 100%",
			"rename from web/old.ts",
			"rename to web/new.ts",
			"",
		}, "\n")
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": renDiff}))
		require.Equal(t, "REVIEW", out.Verdict)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
		require.Len(t, out.Comments, 1)
		require.Equal(t, "pkg/new.go", out.Comments[0].File)

		// Post-reindex rename (already renamed on disk & reindexed under new path).
		require.NoError(t, os.Rename(filepath.Join(dir, "pkg/old.go"), filepath.Join(dir, "pkg/new.go")))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg/new.go"), []byte("package pkg\n\nfunc Old(v any) string {\n\ts := v.(string)\n\treturn s\n}\n"), 0o644))
		require.NoError(t, os.Rename(filepath.Join(dir, "web/old.ts"), filepath.Join(dir, "web/new.ts")))
		srvPost := indexedSiblingServer(t, dir)
		outPost := decodeReviewDiff(t, callReview(t, srvPost, map[string]any{"diff": renDiff}))
		require.Equal(t, review.CheckRan, outPost.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, outPost.Checks.Impact.Status)

		// Mode-only 0-hunk change.
		modeOnly := "diff --git a/pkg/new.go b/pkg/new.go\nold mode 100644\nnew mode 100755\n"
		outMode := decodeReviewDiff(t, callReview(t, srvPost, map[string]any{"diff": modeOnly}))
		require.Equal(t, "APPROVE", outMode.Verdict)
		require.Equal(t, review.CheckNotApplicable, outMode.Checks.Rulepack.Status)
		require.Equal(t, review.CheckNotApplicable, outMode.Checks.Impact.Status)

		// Trailing-blank-line diff & plain diff -u with tab timestamp and spaces.
		plainDiffU := "--- my dir/file name.go\t2026-01-01 00:00:00 +0000\n" +
			"+++ my dir/file name.go\t2026-01-02 00:00:00 +0000\n" +
			"@@ -1,5 +1,6 @@\n" +
			" package p\n" +
			" func F(v any) string {\n" +
			"+\ts := v.(string)\n" +
			" \treturn s\n" +
			" }\n" +
			" \n"
		outPlain := decodeReviewDiff(t, callReview(t, srvPost, map[string]any{"diff": plainDiffU}))
		require.Equal(t, "REVIEW", outPlain.Verdict)
		require.Len(t, outPlain.Comments, 1)
		require.Equal(t, "my dir/file name.go", outPlain.Comments[0].File)
	})
}

func TestReviewDiff_SyntaxBrokenParseErrorsAndTier3Fragments(t *testing.T) {
	t.Run("syntax_broken_across_tier1_tier2a_tier2b_and_ondisk_never_approves", func(t *testing.T) {
		brokenSrc := "package pkg\n\nfunc Broken(v any) {\n\ts := v.(string)\n\t_ = s\n\tfunc ???\n}\n"

		// Tier 1 brand-new syntax-broken file.
		srv := critiqueTestServer(t)
		t1Diff := "diff --git a/broken.go b/broken.go\nnew file mode 100644\n--- /dev/null\n+++ b/broken.go\n@@ -0,0 +1,7 @@\n" +
			"+package pkg\n+\n+func Broken(v any) {\n+\ts := v.(string)\n+\t_ = s\n+\tfunc ???\n+}\n"
		out1 := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": t1Diff}))
		require.Equal(t, "REVIEW", out1.Verdict)
		require.Equal(t, review.CheckPartial, out1.Checks.Rulepack.Status)
		require.NotEmpty(t, out1.Comments, "recovered match must still surface")

		// Syntax-broken with NO rulepack match still must escalate to REVIEW (never CheckRan + APPROVE).
		brokenCleanDiff := "diff --git a/broken2.go b/broken2.go\nnew file mode 100644\n--- /dev/null\n+++ b/broken2.go\n@@ -0,0 +1,3 @@\n+package pkg\n+func ??? {\n+}\n"
		outClean := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": brokenCleanDiff}))
		require.Equal(t, "REVIEW", outClean.Verdict)
		require.Equal(t, review.CheckPartial, outClean.Checks.Rulepack.Status)

		// Tier 2a (unapplied syntax-breaking patch against clean disk file).
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/a.go": "package pkg\n\nfunc OK() {\n\t_ = 1\n}\n"})
		srvDisk := indexedSiblingServer(t, dir)
		t2aDiff := "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -3,3 +3,3 @@ package pkg\n func OK() {\n-\t_ = 1\n+\tfunc ???\n }\n"
		out2a := decodeReviewDiff(t, callReview(t, srvDisk, map[string]any{"diff": t2aDiff}))
		require.Equal(t, "REVIEW", out2a.Verdict)
		require.Equal(t, review.CheckPartial, out2a.Checks.Rulepack.Status)

		// Tier 2b & on-disk syntax-broken file.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg/a.go"), []byte(brokenSrc), 0o644))
		t2bDiff := "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1,5 +1,7 @@\n package pkg\n \n-func OK() {\n-\t_ = 1\n+func Broken(v any) {\n+\ts := v.(string)\n+\t_ = s\n+\tfunc ???\n }\n"
		out2b := decodeReviewDiff(t, callReview(t, srvDisk, map[string]any{"diff": t2bDiff}))
		require.Equal(t, "REVIEW", out2b.Verdict)
		require.Equal(t, review.CheckPartial, out2b.Checks.Rulepack.Status)

		outOnDisk := decodeReviewDiff(t, callReview(t, srvDisk, map[string]any{"scope": "unstaged"}))
		require.Equal(t, "REVIEW", outOnDisk.Verdict)
		require.Equal(t, review.CheckPartial, outOnDisk.Checks.Rulepack.Status)
	})

	t.Run("tier3_fragments_giant_line_no_oom_newcount0_comments_and_out_of_order", func(t *testing.T) {
		srv := critiqueTestServer(t)

		// Mid-function fragment at line 20 (statement-level -> direct func wrapper in 1 parse!).
		midFrag := "diff --git a/pkg/f.go b/pkg/f.go\n--- a/pkg/f.go\n+++ b/pkg/f.go\n@@ -20,2 +20,3 @@ func F(v any) {\n \t_ = 1\n+\ts := v.(string)\n \t_ = s\n"
		before := parser.ParseCount()
		outMid := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": midFrag}))
		after := parser.ParseCount()
		require.Equal(t, uint64(1), after-before, "statement-level Go fragment must go straight to func wrap in 1 parse")
		require.Equal(t, "REVIEW", outMid.Verdict)
		require.Equal(t, review.CheckPartial, outMid.Checks.Rulepack.Status)
		require.Len(t, outMid.Comments, 1)
		require.Equal(t, 21, outMid.Comments[0].Line)

		// Giant NewStart=10000000: zero blank-line padding OOM, accurate line remapping!
		giantFrag := "diff --git a/pkg/huge_line.go b/pkg/huge_line.go\n--- a/pkg/huge_line.go\n+++ b/pkg/huge_line.go\n@@ -10000000,1 +10000000,2 @@\n \t_ = 1\n+\ts := v.(string)\n"
		outGiant := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": giantFrag}))
		require.Len(t, outGiant.Comments, 1)
		require.Equal(t, 10000001, outGiant.Comments[0].Line)
		require.Equal(t, review.CheckPartial, outGiant.Checks.Rulepack.Status)

		// newCount == 0 pure deletion on off-disk file: no underflow, marks partial.
		pureDelOffDisk := "diff --git a/pkg/del.go b/pkg/del.go\n--- a/pkg/del.go\n+++ b/pkg/del.go\n@@ -10,2 +9,0 @@\n-\ta := 1\n-\tb := 2\n"
		outDel := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": pureDelOffDisk}))
		require.Equal(t, "REVIEW", outDel.Verdict)
		require.Equal(t, review.CheckPartial, outDel.Checks.Rulepack.Status)

		// Comment-before-package header at NewStart == 1 parses cleanly, but a
		// hunk is still only part of the file: partial, never APPROVE.
		commentPkg := "diff --git a/pkg/c.go b/pkg/c.go\n--- a/pkg/c.go\n+++ b/pkg/c.go\n@@ -1,3 +1,4 @@\n // license header\n package c\n+var Added = 1\n func OK() {}\n"
		outComment := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": commentPkg}))
		require.Equal(t, "REVIEW", outComment.Verdict)
		require.Equal(t, review.CheckPartial, outComment.Checks.Rulepack.Status)
		require.Equal(t, review.CheckSkipped, outComment.Checks.Impact.Status)

		// Truncated package-prefixed NewStart == 1 hunk skips futile Pass-2 wrap (1 parse only!).
		truncPkg := "diff --git a/pkg/tp.go b/pkg/tp.go\n--- a/pkg/tp.go\n+++ b/pkg/tp.go\n@@ -1,2 +1,3 @@\n package tp\n func Broken( {\n+var X = 1\n"
		before = parser.ParseCount()
		outTrunc := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": truncPkg}))
		after = parser.ParseCount()
		require.Equal(t, uint64(1), after-before, "truncated package-prefixed NewStart==1 hunk must skip futile Pass 2")
		require.Equal(t, review.CheckPartial, outTrunc.Checks.Rulepack.Status)

		// func-prefixed NewStart == 1 syntax-error hunk (unclosed brace) fails Pass 1,
		// marks partial, and queues Pass 2 `package _`.
		funcStart1 := "diff --git a/pkg/fn.go b/pkg/fn.go\n--- a/pkg/fn.go\n+++ b/pkg/fn.go\n@@ -1,2 +1,3 @@\n func F(v any) string {\n+\ts := v.(string)\n \treturn s\n"
		before = parser.ParseCount()
		outFn := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": funcStart1}))
		after = parser.ParseCount()
		require.Equal(t, uint64(2), after-before, "func-prefixed NewStart==1 syntax-error hunk must queue Pass 2 package _")
		require.Equal(t, "REVIEW", outFn.Verdict)
		require.Equal(t, review.CheckPartial, outFn.Checks.Rulepack.Status)
		require.NotEmpty(t, outFn.Comments)
		require.Equal(t, 2, outFn.Comments[0].Line)

		// Statement-level NewStart == 1 syntax-error hunk (unclosed if) fails Pass 1,
		// marks partial, and queues Pass 2 `package _\nfunc _() { ... }`.
		stmtStart1 := "diff --git a/pkg/stmt.go b/pkg/stmt.go\n--- a/pkg/stmt.go\n+++ b/pkg/stmt.go\n@@ -1,1 +1,2 @@\n \tif ok {\n+\ts := v.(string)\n"
		before = parser.ParseCount()
		outStmt := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": stmtStart1}))
		after = parser.ParseCount()
		require.Equal(t, uint64(2), after-before, "statement-level NewStart==1 syntax-error hunk must queue Pass 2 func wrap")
		require.Equal(t, "REVIEW", outStmt.Verdict)
		require.Equal(t, review.CheckPartial, outStmt.Checks.Rulepack.Status)
		require.Len(t, outStmt.Comments, 1)
		require.Equal(t, 2, outStmt.Comments[0].Line)

		// Truncated multi-line inverted-err-check at end of hunk exercises EndLine clamping <= newStart+newCount-1.
		clampFrag := "diff --git a/pkg/clamp.go b/pkg/clamp.go\n--- a/pkg/clamp.go\n+++ b/pkg/clamp.go\n@@ -20,0 +20,2 @@\n+\tif err == nil {\n+\t\treturn err\n"
		outClamp := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": clampFrag}))
		require.Equal(t, review.CheckPartial, outClamp.Checks.Rulepack.Status)
		for _, c := range outClamp.Comments {
			require.GreaterOrEqual(t, c.Line, 20)
			require.LessOrEqual(t, c.Line, 21)
		}

		// Adversarial out-of-order Tier 2a hunks fall back safely to Tier 3 without panic.
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/ord.go": "package pkg\n\nfunc A() {}\n\nfunc B() {}\n"})
		srvDisk := indexedSiblingServer(t, dir)
		outOfOrder := strings.Join([]string{
			"diff --git a/pkg/ord.go b/pkg/ord.go",
			"--- a/pkg/ord.go",
			"+++ b/pkg/ord.go",
			"@@ -5,1 +5,2 @@",
			" func B() {}",
			"+// b",
			"@@ -3,1 +3,2 @@",
			" func A() {}",
			"+// a",
			"",
		}, "\n")
		outOrd := decodeReviewDiff(t, callReview(t, srvDisk, map[string]any{"diff": outOfOrder}))
		require.Equal(t, "REVIEW", outOrd.Verdict)
		require.Equal(t, review.CheckPartial, outOrd.Checks.Rulepack.Status)
	})

	t.Run("clean_mid_file_go_and_modified_ts_escalate_while_new_ts_and_md_honest_not_applicable", func(t *testing.T) {
		srv := critiqueTestServer(t)

		// Clean off-disk mid-file Go fragment -> REVIEW, never APPROVE.
		cleanMidGo := "diff --git a/pkg/clean.go b/pkg/clean.go\n--- a/pkg/clean.go\n+++ b/pkg/clean.go\n@@ -20,2 +20,3 @@\n \tx := 1\n+\ty := 2\n \t_ = x + y\n"
		outGo := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": cleanMidGo}))
		require.Equal(t, "REVIEW", outGo.Verdict)
		require.Equal(t, review.CheckPartial, outGo.Checks.Rulepack.Status)
		humanGo := review.RenderSummary(&review.ReviewReport{Verdict: review.Verdict(outGo.Verdict), Summary: outGo.Summary, Checks: outGo.Checks}, review.AudienceHuman)
		require.NotContains(t, humanGo, "the deterministic rulepack passed")

		// Clean off-disk MODIFIED .ts file without use_llm -> REVIEW (impact skipped, rulepack not_applicable).
		modTS := "diff --git a/web/app.ts b/web/app.ts\n--- a/web/app.ts\n+++ b/web/app.ts\n@@ -1,1 +1,2 @@\n export const a = 1;\n+export const b = 2;\n"
		outTS := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": modTS}))
		require.Equal(t, "REVIEW", outTS.Verdict)
		require.Equal(t, review.CheckNotApplicable, outTS.Checks.Rulepack.Status)
		require.Equal(t, review.CheckSkipped, outTS.Checks.Impact.Status)

		// Brand-new .ts file & empty .md -> APPROVE with honest "no deterministic review rules applied".
		newTS := "diff --git a/web/new.ts b/web/new.ts\nnew file mode 100644\n--- /dev/null\n+++ b/web/new.ts\n@@ -0,0 +1,1 @@\n+export const x = 1;\n"
		outNewTS := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": newTS}))
		require.Equal(t, "APPROVE", outNewTS.Verdict)
		require.Equal(t, review.CheckNotApplicable, outNewTS.Checks.Rulepack.Status)
		require.Equal(t, review.CheckNotApplicable, outNewTS.Checks.Impact.Status)
		humanTS := review.RenderSummary(&review.ReviewReport{Verdict: review.Verdict(outNewTS.Verdict), Summary: outNewTS.Summary, Checks: outNewTS.Checks}, review.AudienceHuman)
		require.Contains(t, humanTS, "no deterministic review rules applied")
		require.NotContains(t, humanTS, "the deterministic rulepack passed")
	})
}

func TestReviewDiff_SeverityPythonAndTestPathExclusion(t *testing.T) {
	srv := critiqueTestServer(t)

	// Error severity -> BLOCK.
	errDiff := strings.Join([]string{
		"diff --git a/pkg/e.go b/pkg/e.go",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/pkg/e.go",
		"@@ -0,0 +1,9 @@",
		"+package pkg",
		"+import \"errors\"",
		"+func Load() error {",
		"+\terr := errors.New(\"x\")",
		"+\tif err == nil {",
		"+\t\treturn err",
		"+\t}",
		"+\treturn nil",
		"+}",
		"",
	}, "\n")
	outErr := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": errDiff}))
	require.Equal(t, "BLOCK", outErr.Verdict)
	require.Equal(t, "go-inverted-err-check", outErr.Comments[0].Rule)

	// Python mutable default arg -> REVIEW, self-comparison -> BLOCK.
	pyMut := "diff --git a/app.py b/app.py\nnew file mode 100644\n--- /dev/null\n+++ b/app.py\n@@ -0,0 +1,2 @@\n+def f(x=[]):\n+    return x\n"
	outPyMut := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": pyMut}))
	require.Equal(t, "REVIEW", outPyMut.Verdict)
	require.Equal(t, "py-mutable-default-arg", outPyMut.Comments[0].Rule)

	pySelf := "diff --git a/app.py b/app.py\nnew file mode 100644\n--- /dev/null\n+++ b/app.py\n@@ -0,0 +1,3 @@\n+def f(x):\n+    if x == x:\n+        return True\n"
	outPySelf := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": pySelf}))
	require.Equal(t, "BLOCK", outPySelf.Verdict)
	require.Equal(t, "py-self-comparison", outPySelf.Comments[0].Rule)

	// Tab-indented Python mid-file fragment -> dedentPython detects py-self-comparison!
	pyTab := "diff --git a/app.py b/app.py\n--- a/app.py\n+++ b/app.py\n@@ -15,2 +15,3 @@\n \tif x == x:\n+\t\treturn 1\n \t\treturn 2\n"
	outPyTab := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": pyTab}))
	require.Equal(t, "BLOCK", outPyTab.Verdict)
	require.Equal(t, "py-self-comparison", outPyTab.Comments[0].Rule)
	require.Equal(t, 15, outPyTab.Comments[0].Line)

	// Rooted tests/sub/a.py excluded by IsTestPath!
	pyTest := "diff --git a/tests/sub/a.py b/tests/sub/a.py\nnew file mode 100644\n--- /dev/null\n+++ b/tests/sub/a.py\n@@ -0,0 +1,2 @@\n+def f(x=[]):\n+    return x\n"
	outPyTest := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": pyTest}))
	require.Equal(t, "APPROVE", outPyTest.Verdict)
	require.Empty(t, outPyTest.Comments)
	require.Equal(t, review.CheckNotApplicable, outPyTest.Checks.Rulepack.Status)
}

func TestReviewDiff_OversizedBinaryAndChunkedBatching(t *testing.T) {
	t.Run("oversized_tier1_tier2a_tier3_and_binary_go_never_false_approve", func(t *testing.T) {
		srv := critiqueTestServer(t)

		// >4 MiB Tier 1 Go file.
		bigLine := "// " + strings.Repeat("x", astquery.DefaultMaxFileSize+64)
		bigT1 := "diff --git a/big.go b/big.go\nnew file mode 100644\n--- /dev/null\n+++ b/big.go\n@@ -0,0 +1,2 @@\n+package p\n+" + bigLine + "\n"
		outT1 := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": bigT1}))
		require.Equal(t, "REVIEW", outT1.Verdict)
		require.Equal(t, review.CheckSkipped, outT1.Checks.Rulepack.Status)
		require.Equal(t, 1, outT1.Checks.Rulepack.FilesSkipped)

		// >4 MiB Tier 2a: 3.95 MiB disk file growing past 4 MiB with NewStart==1 hunk
		// must short-circuit into FilesSkipped (NOT fall through to a Tier 3 partial scan)
		// AND preserve EditedOldSpans impact!
		pad := "// " + strings.Repeat("a", 1024) + "\n"
		near4MiB := "package pkg\n\nfunc Touch() {}\n" + strings.Repeat(pad, 3980) // ~4.08M? Wait: 3980*1028 = 4,091,440 < 4,194,304 (4 MiB)!
		require.Less(t, len(near4MiB), astquery.DefaultMaxFileSize)
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/near.go": near4MiB})
		srvDisk := indexedSiblingServer(t, dir)
		growPatch := "diff --git a/pkg/near.go b/pkg/near.go\n--- a/pkg/near.go\n+++ b/pkg/near.go\n@@ -1,3 +1,4 @@\n package pkg\n \n func Touch() {}\n+// " + strings.Repeat("z", 200*1024) + "\n"
		outNear := decodeReviewDiff(t, callReview(t, srvDisk, map[string]any{"diff": growPatch}))
		require.Equal(t, "REVIEW", outNear.Verdict)
		require.Equal(t, review.CheckSkipped, outNear.Checks.Rulepack.Status, "errOversized must short-circuit, not fall through to a Tier 3 partial scan")
		require.Equal(t, 1, outNear.Checks.Rulepack.FilesSkipped)
		require.Equal(t, review.CheckRan, outNear.Checks.Impact.Status, "EditedOldSpans impact must be preserved when Tier 2a anchors matched")

		// 5 MiB disk file with NewStart==1 hunk -> errOversized on disk read short-circuits cleanly.
		over5MiB := "package pkg\n\nfunc Huge() {}\n" + strings.Repeat(pad, 5000)
		require.Greater(t, len(over5MiB), astquery.DefaultMaxFileSize)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg/huge.go"), []byte(over5MiB), 0o644))
		hugePatch := "diff --git a/pkg/huge.go b/pkg/huge.go\n--- a/pkg/huge.go\n+++ b/pkg/huge.go\n@@ -1,3 +1,4 @@\n package pkg\n \n func Huge() {}\n+var X = 1\n"
		outHuge := decodeReviewDiff(t, callReview(t, srvDisk, map[string]any{"diff": hugePatch}))
		require.Equal(t, "REVIEW", outHuge.Verdict)
		require.Equal(t, review.CheckSkipped, outHuge.Checks.Rulepack.Status)
		require.Equal(t, 1, outHuge.Checks.Rulepack.FilesSkipped)

		// >4 MiB Tier 3 Go file.
		bigT3 := "diff --git a/off.go b/off.go\n--- a/off.go\n+++ b/off.go\n@@ -10,1 +10,2 @@\n package p\n+" + bigLine + "\n"
		outT3 := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": bigT3}))
		require.Equal(t, "REVIEW", outT3.Verdict)
		require.Equal(t, review.CheckSkipped, outT3.Checks.Rulepack.Status)

		// NUL-bearing Go file -> ErrBinarySource -> FilesSkipped + REVIEW.
		nulDiff := "diff --git a/nul.go b/nul.go\nnew file mode 100644\n--- /dev/null\n+++ b/nul.go\n@@ -0,0 +1,2 @@\n+package p\n+var x = \"\x00\"\n"
		outNul := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": nulDiff}))
		require.Equal(t, "REVIEW", outNul.Verdict)
		require.Equal(t, review.CheckSkipped, outNul.Checks.Rulepack.Status)
		require.Equal(t, 1, outNul.Checks.Rulepack.FilesSkipped)
	})

	t.Run("chunked_batch_flush_preserves_in_memory_sources_across_flushes", func(t *testing.T) {
		origCap := reviewBatchCapBytes
		reviewBatchCapBytes = 120 // force multiple flushes across 3 small files
		t.Cleanup(func() { reviewBatchCapBytes = origCap })

		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/t2a.go": "package pkg\n\nfunc CleanOnDisk(v any) string {\n\treturn \"ok\"\n}\n",
		})
		srv := indexedSiblingServer(t, dir)

		// 3 files: Tier 1 (not on disk), Tier 2a (unapplied bug not on disk), Tier 3 (off disk).
		// If chunked batching ever cleared Source too early and fell through to disk,
		// Tier 1 and Tier 3 would ENOENT and Tier 2a would read clean disk and miss the bug!
		diff := strings.Join([]string{
			"diff --git a/pkg/t1.go b/pkg/t1.go",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/pkg/t1.go",
			"@@ -0,0 +1,6 @@",
			"+package pkg",
			"+",
			"+func T1(v any) string {",
			"+\ts := v.(string)",
			"+\treturn s",
			"+}",
			"diff --git a/pkg/t2a.go b/pkg/t2a.go",
			"--- a/pkg/t2a.go",
			"+++ b/pkg/t2a.go",
			"@@ -3,3 +3,4 @@ package pkg",
			" func CleanOnDisk(v any) string {",
			"+\ts := v.(string)",
			"-\treturn \"ok\"",
			"+\treturn s",
			" }",
			"diff --git a/pkg/t3.go b/pkg/t3.go",
			"--- a/pkg/t3.go",
			"+++ b/pkg/t3.go",
			"@@ -20,1 +20,2 @@",
			" \t_ = 1",
			"+\ts := v.(string)",
			"",
		}, "\n")
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": diff}))
		require.Equal(t, "REVIEW", out.Verdict)
		require.Equal(t, 3, out.Total, "all 3 in-memory targets across multiple flushed batches must be scanned cleanly: %+v", out.Comments)
		require.Equal(t, 2, out.Checks.Rulepack.FilesChecked)
		require.Equal(t, 1, out.Checks.Rulepack.FilesSkipped)
	})
}

func TestReviewDiff_Tier2aStaleGroundingSymbolOnlyGraphAndStandalone(t *testing.T) {
	t.Run("tier2a_new_loop_query_not_dropped_by_stale_loop_depth_zero", func(t *testing.T) {
		// Indexed function initially has NO loop (loop_depth == 0).
		baseSrc := "package pkg\n\ntype DB interface{ Query(string) }\n\nfunc Fetch(db DB, ids []string) {\n\t_ = db\n\t_ = ids\n}\n"
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/q.go": baseSrc})
		srv := indexedSiblingServer(t, dir)

		// Unapplied Tier 2a patch introduces a `for` loop calling db.Query.
		patch := strings.Join([]string{
			"diff --git a/pkg/q.go b/pkg/q.go",
			"--- a/pkg/q.go",
			"+++ b/pkg/q.go",
			"@@ -5,4 +5,5 @@ type DB interface{ Query(string) }",
			" func Fetch(db DB, ids []string) {",
			"-\t_ = db",
			"-\t_ = ids",
			"+\tfor _, id := range ids {",
			"+\t\tdb.Query(id)",
			"+\t}",
			" }",
			"",
		}, "\n")
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": patch}))
		require.Equal(t, "REVIEW", out.Verdict)
		require.Len(t, out.Comments, 1, "Tier 2a must NOT drop new loop query using stale pre-patch loop_depth==0")
		require.Equal(t, "go-loop-query-call", out.Comments[0].Rule)
	})

	t.Run("symbol_only_graph_line1_edit_and_non_rulepack_ts_and_test_go", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/a.go":      "package pkg\n\nfunc A() int { return 1 }\n",
			"pkg/a_test.go": "package pkg\n\nfunc TestA() {}\n",
			"web/app.ts":    "export function render() { return 1; }\n",
		})
		cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
		gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "symonly"}}}
		gc.SetConfigPath(cfgPath)
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)
		gTrack := graph.New()
		mi := indexer.NewMultiIndexer(gTrack, testRegistry(), search.NewNull(), cm, zap.NewNop())
		_, err = mi.TrackRepoCtx(context.Background(), cm.Global().ReposSnapshot()[0])
		require.NoError(t, err)
		// Build a symbol-only graph with NO KindFile nodes so PK GetNode(file) misses.
		gSymOnly := graph.New()
		for _, n := range gTrack.AllNodes() {
			if n != nil && n.Kind != graph.KindFile {
				gSymOnly.AddNode(n)
			}
		}
		// Keep the indexer's per-file content records: only the file nodes
		// are missing, not the version Tier 2 coordinates are checked against.
		metas, err := gTrack.FileMetasForRepo("symonly")
		require.NoError(t, err)
		require.NotEmpty(t, metas)
		require.NoError(t, gSymOnly.SetFileMetas("symonly", metas))
		require.Nil(t, gSymOnly.GetNode("symonly/pkg/a.go"), "symbol-only graph must lack KindFile nodes")
		require.NotEmpty(t, gSymOnly.GetFileNodes("symonly/pkg/a.go"))
		srvSym := NewServer(query.NewEngine(gSymOnly), gSymOnly, nil, nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm, MultiIndexer: mi})

		// Line-1 pure insertion on Go, comment edit on _test.go, and body edit on .ts.
		diff := strings.Join([]string{
			"diff --git a/pkg/a.go b/pkg/a.go",
			"--- a/pkg/a.go",
			"+++ b/pkg/a.go",
			"@@ -0,0 +1,1 @@",
			"+// top comment",
			"diff --git a/pkg/a_test.go b/pkg/a_test.go",
			"--- a/pkg/a_test.go",
			"+++ b/pkg/a_test.go",
			"@@ -1,3 +1,4 @@",
			" package pkg",
			"+// test note",
			" ",
			" func TestA() {}",
			"diff --git a/web/app.ts b/web/app.ts",
			"--- a/web/app.ts",
			"+++ b/web/app.ts",
			"@@ -1,1 +1,1 @@",
			"-export function render() { return 1; }",
			"+export function render() { return 2; }",
			"",
		}, "\n")
		out := decodeReviewDiff(t, callReview(t, srvSym, map[string]any{"repo": "symonly", "diff": diff}))
		require.Equal(t, "APPROVE", out.Verdict)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status, "symbol-only graph line-1/comment/.ts/_test.go edits must all report Impact=ran")
		require.Equal(t, 3, out.Checks.Impact.FilesChecked)
	})

	t.Run("standalone_server_explicit_repo_dot_and_dir", func(t *testing.T) {
		dir, _ := reviewGitRepo(t)
		srv := indexedSiblingServer(t, dir)
		require.Nil(t, srv.multiIndexer)

		// On-disk with repo: dir.
		outDisk := decodeReviewDiff(t, callReview(t, srv, map[string]any{"repo": dir, "base": "base-ref"}))
		require.Equal(t, "BLOCK", outDisk.Verdict)
		require.Equal(t, review.CheckRan, outDisk.Checks.Rulepack.Status)

		// Pasted diff with repo: "." and repo: dir.
		diff := "diff --git a/x.go b/x.go\nnew file mode 100644\n--- /dev/null\n+++ b/x.go\n@@ -0,0 +1,2 @@\n+package x\n+var A = 1\n"
		outDot := decodeReviewDiff(t, callReview(t, srv, map[string]any{"repo": ".", "diff": diff}))
		require.Equal(t, "APPROVE", outDot.Verdict)
		require.Equal(t, review.CheckRan, outDot.Checks.Rulepack.Status)
	})
}

// TestReviewDiff_PastedAppendOnCommittedFileReadsThePostImage pins the tier
// choice for a pasted end-of-file append. With the default three lines of
// context, the hunk's old side is only the lines before the append, and those
// lines sit at the same place in the post-image. With the post-image on disk,
// the review must read the file as the post-image (Tier 2b). Applying the
// patch again (Tier 2a) reads the edit through old-side spans, and an append
// has none, so the appended method was missing from the changed symbols.
func TestReviewDiff_PastedAppendOnCommittedFileReadsThePostImage(t *testing.T) {
	const rel = "pkg/w.go"
	base := "package pkg\n\ntype Store struct{}\n\nfunc Existing(v any) string {\n\treturn \"\"\n}\n"
	post := base + "\n// Validate checks the store.\nfunc (s Store) Validate(v any) string {\n\tx := v.(string)\n\treturn x\n}\n"
	patch := gitDiffOf(t, rel, base, post)

	t.Run("post_image_on_disk", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{rel: post})
		out := decodeReviewPackDiff(t, callReviewPack(t, indexedSiblingServer(t, dir), map[string]any{"diff": patch}))
		require.NotNil(t, out.Checks)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
		ids := make([]string, 0, len(out.ChangedSymbols))
		for _, cs := range out.ChangedSymbols {
			ids = append(ids, cs.ID)
		}
		require.Contains(t, ids, "pkg/w.go::Store.Validate", "the appended method is the change under review")
	})

	t.Run("pre_image_on_disk", func(t *testing.T) {
		// The same diff against the real pre-image still applies the patch
		// (Tier 2a), so the rulepack sees the appended line once, at its
		// post-image line.
		dir := initReviewDiffGitRepo(t, map[string]string{rel: base})
		out := decodeReviewDiff(t, callReview(t, indexedSiblingServer(t, dir), map[string]any{"diff": patch}))
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
		require.Len(t, out.Comments, 1)
		require.Equal(t, "go-unchecked-type-assertion", out.Comments[0].Rule)
		require.Equal(t, 11, out.Comments[0].Line)
	})
}

func TestReviewDiff_MalformedEmptyAndOnDiskParity(t *testing.T) {
	t.Run("malformed_non_string_and_explicit_empty_diff", func(t *testing.T) {
		dir, _ := reviewGitRepo(t)
		srv := indexedSiblingServer(t, dir)

		// Nonempty malformed diff & YAML frontmatter -> tool error.
		for _, bad := range []string{"not a unified diff", "---\ntitle: yaml\n---\nbody\n"} {
			res := callReview(t, srv, map[string]any{"diff": bad})
			require.True(t, res.IsError, "malformed diff %q must error", bad)
		}

		// Non-string diff across all 4 handlers (including critique_review with findings).
		resRev := callReview(t, srv, map[string]any{"diff": 123})
		require.True(t, resRev.IsError)
		require.Contains(t, toolText(resRev), "diff must be a string")

		resPack := callReviewPack(t, srv, map[string]any{"diff": 123})
		require.True(t, resPack.IsError)
		require.Contains(t, toolText(resPack), "diff must be a string")

		postReq := mcplib.CallToolRequest{}
		postReq.Params.Arguments = map[string]any{"number": float64(1), "dry_run": true, "diff": 123}
		resPost, err := srv.handlePostReview(t.Context(), postReq)
		require.NoError(t, err)
		require.True(t, resPost.IsError)
		require.Contains(t, toolText(resPost), "diff must be a string")

		critReq := mcplib.CallToolRequest{}
		critReq.Params.Arguments = map[string]any{"findings": critiqueFindingsJSON, "diff": 123}
		resCrit, err := srv.handleCritiqueReview(t.Context(), critReq)
		require.NoError(t, err)
		require.True(t, resCrit.IsError)
		require.Contains(t, toolText(resCrit), "diff must be a string")

		// A blank diff is not a supplied diff: the working tree is reviewed,
		// so an unstaged bug is still found instead of an empty APPROVE.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "internal/svc/dirty.go"), []byte(reviewRulepackFixture), 0o644))
		runGitT(t, dir, "add", "-N", "internal/svc/dirty.go")

		for _, blank := range []string{"", " \n"} {
			outEmpty := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": blank}))
			require.Equal(t, "REVIEW", outEmpty.Verdict, "diff %q", blank)
			require.NotEmpty(t, outEmpty.Comments, "diff %q", blank)
			require.Equal(t, review.CheckRan, outEmpty.Checks.Rulepack.Status, "diff %q", blank)
		}

		// Without a working tree a blank diff has nothing to review.
		bare := critiqueTestServer(t)
		require.True(t, callReview(t, bare, map[string]any{"diff": ""}).IsError)
	})

	t.Run("on_disk_unindexed_git_add_N_binary_and_delete_rename_parity", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/a.go":   "package pkg\n\nfunc A() {}\n",
			"pkg/idx.go": "package pkg\n\nfunc Idx() {}\n",
		})
		srv := indexedSiblingServer(t, dir)

		// 1. Unindexed `git add -N` file with bug MUST be scanned on-disk (not silently not_applicable!).
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg/unindexed.go"), []byte(reviewRulepackFixture), 0o644))
		runGitT(t, dir, "add", "-N", "pkg/unindexed.go")
		outUnidx := decodeReviewDiff(t, callReview(t, srv, map[string]any{"scope": "unstaged"}))
		require.Equal(t, "REVIEW", outUnidx.Verdict)
		require.Equal(t, review.CheckRan, outUnidx.Checks.Rulepack.Status)
		require.Len(t, outUnidx.Comments, 1)
		require.Equal(t, "pkg/unindexed.go", outUnidx.Comments[0].File)

		// Reset and test rename a.go -> b.go + added a.go.
		runGitT(t, dir, "reset", "--hard", "HEAD")
		_ = os.Remove(filepath.Join(dir, "pkg/unindexed.go"))
		runGitT(t, dir, "mv", "pkg/a.go", "pkg/b.go")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg/a.go"), []byte(reviewRulepackFixture), 0o644))
		runGitT(t, dir, "add", "pkg/a.go")
		outRenAdd := decodeReviewDiff(t, callReview(t, srv, map[string]any{"scope": "staged"}))
		require.Equal(t, "REVIEW", outRenAdd.Verdict)
		require.Equal(t, review.CheckRan, outRenAdd.Checks.Rulepack.Status)
		require.Len(t, outRenAdd.Comments, 1)
		require.Equal(t, "pkg/a.go", outRenAdd.Comments[0].File)

		// Binary fixture parity:
		// (a) unindexed binary .go -> not_applicable / not_applicable -> APPROVE
		binUnidx := "diff --git a/pkg/fix.go b/pkg/fix.go\nindex 111..222 100644\nBinary files a/pkg/fix.go and b/pkg/fix.go differ\n"
		outBinUnidx := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": binUnidx}))
		require.Equal(t, "APPROVE", outBinUnidx.Verdict)
		require.Equal(t, review.CheckNotApplicable, outBinUnidx.Checks.Rulepack.Status)
		require.Equal(t, review.CheckNotApplicable, outBinUnidx.Checks.Impact.Status)

		// (b) indexed .go overwritten with binary -> Impact: skipped -> REVIEW
		binIdx := "diff --git a/pkg/idx.go b/pkg/idx.go\nindex 111..222 100644\nBinary files a/pkg/idx.go and b/pkg/idx.go differ\n"
		outBinIdx := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": binIdx}))
		require.Equal(t, "REVIEW", outBinIdx.Verdict)
		require.Equal(t, review.CheckNotApplicable, outBinIdx.Checks.Rulepack.Status)
		require.Equal(t, review.CheckSkipped, outBinIdx.Checks.Impact.Status)

		// (c) deleting an indexed binary file -> Impact: ran -> APPROVE
		binDel := "diff --git a/pkg/idx.go b/pkg/idx.go\ndeleted file mode 100644\nBinary files a/pkg/idx.go and /dev/null differ\n"
		outBinDel := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": binDel}))
		require.Equal(t, "APPROVE", outBinDel.Verdict)
		require.Equal(t, review.CheckRan, outBinDel.Checks.Impact.Status)

		// (d) mode-only chmod +x script.py -> not_applicable / not_applicable -> APPROVE
		chmodPy := "diff --git a/script.py b/script.py\nold mode 100644\nnew mode 100755\n"
		outChmod := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": chmodPy}))
		require.Equal(t, "APPROVE", outChmod.Verdict)
		require.Equal(t, review.CheckNotApplicable, outChmod.Checks.Rulepack.Status)
		require.Equal(t, review.CheckNotApplicable, outChmod.Checks.Impact.Status)
	})
}

func TestReviewDiff_SecurityIsolationViewsAndMultiCommit(t *testing.T) {
	t.Run("cross_workspace_isolation_pasted_and_ondisk", func(t *testing.T) {
		rootA := filepath.Join(t.TempDir(), "alpha", "repo-a")
		rootB := filepath.Join(t.TempDir(), "beta", "repo-b")
		rootC := filepath.Join(t.TempDir(), "beta", "repo-c")
		for _, pair := range []struct {
			root string
			rel  string
			src  string
		}{
			{rootA, "main.go", "package main\n\nfunc SecretAlpha() {}\n"},
			{rootB, "b.go", "package b\n\nfunc B() {}\n"},
			{rootC, "c.go", "package c\n\nfunc C() {}\n"},
		} {
			abs := filepath.Join(pair.root, pair.rel)
			require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
			require.NoError(t, os.WriteFile(abs, []byte(pair.src), 0o644))
		}

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		gc := &config.GlobalConfig{
			Repos: []config.RepoEntry{
				{Path: rootA, Name: "repo-a", Workspace: "alpha"},
				{Path: rootB, Name: "repo-b", Workspace: "beta"},
				{Path: rootC, Name: "repo-c", Workspace: "beta"},
			},
		}
		gc.SetConfigPath(cfgPath)
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)

		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		g := graph.New()
		mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
		for _, e := range cm.Global().ReposSnapshot() {
			_, err := mi.TrackRepoCtx(context.Background(), e)
			require.NoError(t, err)
		}
		srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm, MultiIndexer: mi})
		srv.RunAnalysis()

		// Session bound to workspace "beta" (cwd is parent containing repo-b & repo-c, so repoPrefix == "").
		betaDir := filepath.Dir(rootB)
		betaCtx := WithSessionCWD(WithSessionID(t.Context(), "sess-beta"), betaDir)
		// Bind session scope to beta workspace explicitly if needed via session registry or CWD.
		// Even if diff references repo-a/main.go with NO repo arg, zero alpha symbols may leak!
		diffAlpha := "diff --git a/repo-a/main.go b/repo-a/main.go\n--- a/repo-a/main.go\n+++ b/repo-a/main.go\n@@ -1,3 +1,4 @@\n package main\n \n func SecretAlpha() {}\n+var X = 1\n"
		out := decodeReviewPackDiff(t, callReviewPackCtx(t, betaCtx, srv, map[string]any{"diff": diffAlpha}))
		require.Empty(t, out.ChangedSymbols, "beta session must leak zero symbols from alpha")
		require.Equal(t, review.CheckSkipped, out.Checks.Impact.Status)

		// On-disk with disallowed repo arg refuses before shelling out to git.
		resOnDisk := callReviewCtx(t, betaCtx, srv, map[string]any{"repo": "repo-a"})
		require.True(t, resOnDisk.IsError, "cross-workspace on-disk review must fail")
		require.NotContains(t, toolText(resOnDisk), "git diff failed", "disallowed repo must refuse before shelling out to git")
	})

	t.Run("mixed_tier_prefix_shadow_and_concatenated_multi_commit_invalidation", func(t *testing.T) {
		srv, prefix := setupPrefixedReviewServer(t, map[string]string{
			"widget.go":        "package pkg\n\nfunc Shadow(v any) string {\n\ts := v.(string)\n\treturn s\n}\n",
			"repo-a/widget.go": "package pkg\n\nfunc Nested(v any) string {\n\treturn \"ok\"\n}\n",
		})
		require.Equal(t, "repo-a", prefix)

		// Single pasted diff touching BOTH Tier 2b `widget.go` AND Tier 2a `repo-a/widget.go`!
		mixedDiff := strings.Join([]string{
			"diff --git a/widget.go b/widget.go",
			"--- a/widget.go",
			"+++ b/widget.go",
			"@@ -3,3 +3,4 @@ package pkg",
			" func Shadow(v any) string {",
			"+\ts := v.(string)",
			" \treturn s",
			" }",
			"diff --git a/repo-a/widget.go b/repo-a/widget.go",
			"--- a/repo-a/widget.go",
			"+++ b/repo-a/widget.go",
			"@@ -3,3 +3,4 @@ package pkg",
			" func Nested(v any) string {",
			"+\ts := v.(string)",
			"-\treturn \"ok\"",
			"+\treturn s",
			" }",
			"",
		}, "\n")
		out := decodeReviewDiff(t, callReview(t, srv, map[string]any{"repo": "repo-a", "diff": mixedDiff}))
		require.Equal(t, "REVIEW", out.Verdict)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status)
		files := map[string]bool{}
		for _, c := range out.Comments {
			files[c.File] = true
		}
		require.True(t, files["widget.go"], "Tier 2b top-level shadow attributed accurately")
		require.True(t, files["repo-a/widget.go"], "Tier 2a prefix-shadowed nested file attributed accurately")

		// Concatenated multi-commit diff: commit 1 modifies widget.go (Tier 2b), commit 2 deletes widget.go.
		// Stale view.Sources / LineMaps / verifiedPostDisk must all be cleared!
		concatDiff := strings.Join([]string{
			"diff --git a/widget.go b/widget.go",
			"--- a/widget.go",
			"+++ b/widget.go",
			"@@ -3,3 +3,4 @@ package pkg",
			" func Shadow(v any) string {",
			"+\ts := v.(string)",
			" \treturn s",
			" }",
			"diff --git a/widget.go b/widget.go",
			"deleted file mode 100644",
			"--- a/widget.go",
			"+++ /dev/null",
			"@@ -1,6 +0,0 @@",
			"-package pkg",
			"-",
			"-func Shadow(v any) string {",
			"-\ts := v.(string)",
			"-\treturn s",
			"-}",
			"",
		}, "\n")
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"repo": "repo-a", "diff": concatDiff}
		rootA, _ := srv.diffRepoScope(t.Context(), "repo-a")
		prep, err := srv.prepareReviewChangeset(t.Context(), req, reviewChangesetOpts{
			repoRoot:        rootA,
			repoPrefix:      "repo-a",
			diffText:        concatDiff,
			diffProvided:    true,
			needImpact:      true,
			needChangeView:  true,
			needPackSources: true,
		})
		require.NoError(t, err)
		require.NotNil(t, prep.changeView)
		_, okRead := prep.changeView.ReadFile("widget.go")
		require.False(t, okRead, "deleted path in concatenated diff must clear verifiedPostDisk and refuse stale disk reads")
		_, okSrc := prep.changeView.Sources["widget.go"]
		require.False(t, okSrc, "deleted path must clear view.Sources")
	})

	t.Run("traversal_unsafe_paths_and_git_ref_committed_tree_view", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/secret.go": "package pkg\n\nfunc Secret() {}\n",
			"pkg/a.go":      "package pkg\n\nfunc A() {}\n",
		})
		// Plant a repo-local .gortex/review.yaml that would raise severity to critical if read on git_ref!
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".gortex"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex", "review.yaml"), []byte("rules:\n  - name: strict\n    path: '**'\n    severity: critical\n"), 0o644))
		srv := indexedSiblingServer(t, dir)

		// Traversal / Windows / POSIX / leading-space paths never leak graph or disk.
		unsafeDiff := strings.Join([]string{
			"diff --git a/a/b/../../pkg/secret.go b/a/b/../../pkg/secret.go",
			"deleted file mode 100644",
			"--- a/a/b/../../pkg/secret.go",
			"+++ /dev/null",
			"@@ -1,3 +0,0 @@",
			"-package pkg",
			"-",
			"-func Secret() {}",
			"--- C:/Windows/win.ini",
			"+++ C:/Windows/win.ini",
			"@@ -1,1 +1,1 @@",
			"-a",
			"+b",
			"--- a/ /etc/passwd",
			"+++ b/ /etc/passwd",
			"@@ -1,1 +1,1 @@",
			"-a",
			"+b",
			"",
		}, "\n")
		outUnsafe := decodeReviewPackDiff(t, callReviewPack(t, srv, map[string]any{"diff": unsafeDiff}))
		require.Empty(t, outUnsafe.ChangedSymbols, "unsafe deleted path with SkipGraphJoin must leak zero symbols")

		// git_ref committed-tree view:
		refCtx := withRequestView(t.Context(), &requestView{
			reader:   srv.graph,
			viewRoot: dir,
			materialized: &graphview.RepoView{
				ID:     graphview.RepoViewID{RepoPrefix: ""},
				Reader: srv.graph, // empty Layers -> viewReadsCommittedTree == true!
			},
		})
		require.True(t, requestReadsCommittedTree(refCtx))

		// On-disk review on git_ref must return errViewHasNoWorkingCopy without running git.
		resRefDisk := callReviewCtx(t, refCtx, srv, map[string]any{"scope": "unstaged"})
		require.True(t, resRefDisk.IsError)
		require.Contains(t, toolText(resRefDisk), errViewHasNoWorkingCopy.Error())

		// Pasted diff on git_ref: never reads live disk (so .gortex/review.yaml severity=critical is NOT loaded,
		// Tier 2 does NOT match disk, ChangeView.ReadFile returns false, identityEditForSymbol returns false).
		refDiff := "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1,3 +1,4 @@\n package pkg\n \n func A() {}\n+var X = func(v any) string { s := v.(string); return s }\n"
		outRef := decodeReviewDiff(t, callReviewCtx(t, refCtx, srv, map[string]any{"diff": refDiff}))
		require.Equal(t, "REVIEW", outRef.Verdict, "git_ref must not read live .gortex/review.yaml to escalate warning to critical/BLOCK")
		_, okID := srv.identityEditForSymbol(refCtx, "pkg/a.go::A")
		require.False(t, okID, "identityEditForSymbol must refuse on git_ref committed-tree view")

		// critique_review early-findings on git_ref must skip changesetRawDiff (grounding stays empty).
		var gotCritPrompt string
		srv.critiqueLLMGenOverride = func() review.LLMGen {
			return func(_ context.Context, prompt string, _ int) (string, error) {
				gotCritPrompt = prompt
				return "[]", nil
			}
		}
		t.Cleanup(func() { srv.critiqueLLMGenOverride = nil })
		critReq := mcplib.CallToolRequest{}
		critReq.Params.Arguments = map[string]any{"findings": critiqueFindingsJSON}
		critRes, err := srv.handleCritiqueReview(refCtx, critReq)
		require.NoError(t, err)
		require.False(t, critRes.IsError)
		require.NotContains(t, gotCritPrompt, "diff --git", "critique_review on git_ref must not read live working tree diff")
	})

	t.Run("cross_repo_symlink_refused_by_confiner", func(t *testing.T) {
		rootA := filepath.Join(t.TempDir(), "repo-a")
		rootB := filepath.Join(t.TempDir(), "repo-b")
		require.NoError(t, os.MkdirAll(rootA, 0o755))
		require.NoError(t, os.MkdirAll(rootB, 0o755))
		secretPath := filepath.Join(rootB, "secret.go")
		require.NoError(t, os.WriteFile(secretPath, []byte("package b\n\nfunc Secret(v any) { s := v.(string); _ = s }\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(rootA, "ok.go"), []byte("package a\n"), 0o644))

		require.NoError(t, os.WriteFile(filepath.Join(rootA, "empty.go"), nil, 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(rootA, "dir.go"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(rootA, "big.go"), make([]byte, astquery.DefaultMaxFileSize+1), 0o644))

		confine, err := openReviewDiskConfine(rootA, nil)
		require.NoError(t, err)
		defer confine.Close()

		// Escapes are refused by the root descriptor itself.
		_, err = confine.readRegularBoundedWithinRoot("../repo-b/secret.go")
		require.Error(t, err, "relative escape must be refused")
		_, err = confine.readRegularBoundedWithinRoot(secretPath)
		require.Error(t, err, "absolute path must be refused")
		_, err = confine.readRegularBoundedWithinRoot("dir.go")
		require.ErrorIs(t, err, errNotRegularFile, "directory must be refused as non-regular")
		_, err = confine.readRegularBoundedWithinRoot("big.go")
		require.ErrorIs(t, err, errOversized)
		empty, err := confine.readRegularBoundedWithinRoot("empty.go")
		require.NoError(t, err)
		require.NotNil(t, empty, "0-byte regular file must read as non-nil []byte{}")
		require.Empty(t, empty)

		// Concurrent reads through one root under -race.
		done := make(chan error, 8)
		for i := 0; i < 8; i++ {
			go func() {
				_, rerr := confine.readRegularBoundedWithinRoot("ok.go")
				done <- rerr
			}()
		}
		for i := 0; i < 8; i++ {
			require.NoError(t, <-done)
		}

		// Symlink check (skipped only if OS/privilege forbids creating symlinks).
		linkPath := filepath.Join(rootA, "link.go")
		if err := os.Symlink(secretPath, linkPath); err == nil {
			_, err = confine.readRegularBoundedWithinRoot("link.go")
			require.Error(t, err, "cross-repo symlink must be refused by the root descriptor")
			_, err = readRegularBoundedOneShot(rootA, "link.go", nil)
			require.Error(t, err, "one-shot reads must refuse the cross-repo symlink too")
		}

		require.NoError(t, confine.Close())
		require.NoError(t, confine.Close(), "Close must be idempotent")
	})

	t.Run("relative_repo_root_and_refused_root_fail_closed", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/a.go": "package pkg\n"})
		srv := indexedSiblingServer(t, dir)
		authority := srv.reviewRootAuthorityForRequest(t.Context())

		t.Chdir(dir)
		conf, err := openReviewDiskConfine(".", authority)
		require.NoError(t, err, "relative repo root must resolve to the indexed absolute root")
		data, err := conf.readRegularBoundedWithinRoot("pkg/a.go")
		require.NoError(t, err)
		require.Equal(t, "package pkg\n", string(data))
		require.NoError(t, conf.Close())

		canonDir, err := pathguard.EvalLinks(dir)
		require.NoError(t, err)
		trusted, canonical, err := authority(filepath.Join(dir, "pkg"))
		require.NoError(t, err)
		require.Equal(t, filepath.Clean(canonDir), trusted, "the indexed root that admitted the path is its trust anchor")
		require.Equal(t, filepath.Join(filepath.Clean(canonDir), "pkg"), canonical)

		outside := t.TempDir()
		_, err = openReviewDiskConfine(outside, authority)
		require.Error(t, err, "a root outside every indexed repository must be refused")

		prep, err := srv.preparePastedDiffChangeset(t.Context(), reviewChangesetOpts{
			repoRoot:       outside,
			diffText:       "diff --git a/pkg/a.go b/pkg/a.go\n--- a/pkg/a.go\n+++ b/pkg/a.go\n@@ -1 +1 @@\n-package pkg\n+package pkg // x\n",
			diffProvided:   true,
			needChangeView: true,
		}, true, true)
		require.NoError(t, err)
		require.False(t, prep.diskReadAllowed, "a refused root must turn disk reads off for downstream handlers")
		_, ok := prep.changeView.ReadFile("pkg/a.go")
		require.False(t, ok)
	})

	t.Run("unapplied_delete_and_rename_never_render_undeleted_disk_as_additions", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/del.go": "package pkg\n\nfunc DeletedFn() {\n\t_ = 1\n}\n",
		})
		srv := indexedSiblingServer(t, dir)
		delDiff := strings.Join([]string{
			"diff --git a/pkg/del.go b/pkg/del.go",
			"deleted file mode 100644",
			"--- a/pkg/del.go",
			"+++ /dev/null",
			"@@ -1,5 +0,0 @@",
			"-package pkg",
			"-",
			"-func DeletedFn() {",
			"-\t_ = 1",
			"-}",
			"",
		}, "\n")
		out := decodeReviewPackDiff(t, callReviewPack(t, srv, map[string]any{
			"diff":         delDiff,
			"include_pack": true,
		}))
		require.NotNil(t, out.Pack)
		require.Len(t, out.Pack.Changed, 1)
		require.Contains(t, out.Pack.Changed[0].Diff, "-func DeletedFn() {")
		require.NotContains(t, out.Pack.Changed[0].Diff, "+func DeletedFn() {", "unapplied delete must never fall back to undeleted disk bytes as + additions")
	})

	t.Run("git_ref_review_pack_llm_and_include_pack_never_reads_live_disk", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/a.go":      "package pkg\n\nfunc A() {}\n",
			"pkg/caller.go": "package pkg\n\nfunc Caller() { A() }\n",
		})
		srv := indexedSiblingServer(t, dir)
		refCtx := withRequestView(t.Context(), &requestView{
			reader:   srv.graph,
			viewRoot: dir,
			materialized: &graphview.RepoView{
				ID:     graphview.RepoViewID{RepoPrefix: ""},
				Reader: srv.graph,
			},
		})
		srv.reviewLLMGenWithUsageOverride = func() review.LLMGenWithUsage {
			return func(_ context.Context, _ string, _ int) (string, llm.TokenUsage, error) {
				return "[]", llm.TokenUsage{}, nil
			}
		}
		t.Cleanup(func() { srv.reviewLLMGenWithUsageOverride = nil })

		// Use a FileDeleted diff for pkg/a.go so pkg/a.go::A maps via committed-tree
		// graphReader and populates pkg/caller.go::Caller in out.Pack.Callers.
		delDiff := strings.Join([]string{
			"diff --git a/pkg/a.go b/pkg/a.go",
			"deleted file mode 100644",
			"--- a/pkg/a.go",
			"+++ /dev/null",
			"@@ -1,3 +0,0 @@",
			"-package pkg",
			"-",
			"-func A() {}",
			"",
		}, "\n")
		out := decodeReviewPackDiff(t, callReviewPackCtx(t, refCtx, srv, map[string]any{
			"diff":         delDiff,
			"use_llm":      true,
			"include_pack": true,
		}))
		require.NotNil(t, out.Pack)
		require.NotEmpty(t, out.Pack.Callers, "deleted symbol must populate Pack.Callers from committed-tree graph")
		for _, c := range out.Pack.Callers {
			require.Empty(t, c.Source, "git_ref review_pack must never read caller source from live disk")
		}
	})

	t.Run("tier2a_mismatched_old_path_and_unsafe_rename_impact_safety", func(t *testing.T) {
		dir := initReviewDiffGitRepo(t, map[string]string{
			"pkg/secret.go": "package pkg\n\nfunc Secret() int {\n\treturn 42\n}\n",
			"pkg/safe.go":   "package pkg\n\nfunc Safe() int {\n\treturn 1\n}\n",
			"pkg/old.go":    "package pkg\n\nfunc OldFn() int {\n\treturn 1\n}\n",
			"pkg/new.go":    "package pkg\n\nfunc NewFn() int {\n\treturn 2\n}\n",
		})
		srv := indexedSiblingServer(t, dir)

		// 1a. Mismatched unsafe OldPath (--- a/a/b/../../pkg/secret.go) with safe NewPath (+++ b/pkg/safe.go)
		// matching pkg/safe.go on disk: Tier 2a must stamp EditedOldSpans with verified safe path2a ("pkg/safe.go"),
		// never leaking pkg/secret.go into ChangedSymbols or FileRisk.
		unsafeOldDiff := strings.Join([]string{
			"--- a/a/b/../../pkg/secret.go",
			"+++ b/pkg/safe.go",
			"@@ -3,3 +3,3 @@ package pkg",
			" func Safe() int {",
			"-\treturn 1",
			"+\treturn 2",
			" }",
			"",
		}, "\n")
		outUnsafeOld := decodeReviewPackDiff(t, callReviewPack(t, srv, map[string]any{"diff": unsafeOldDiff}))
		require.NotNil(t, outUnsafeOld.Checks)
		require.Equal(t, review.CheckRan, outUnsafeOld.Checks.Impact.Status)
		var sawSafe, sawSecret bool
		for _, cs := range outUnsafeOld.ChangedSymbols {
			if cs.Name == "Safe" {
				sawSafe = true
			}
			if cs.Name == "Secret" || strings.Contains(cs.ID, "secret.go") {
				sawSecret = true
			}
		}
		require.True(t, sawSafe, "verified safe NewPath pkg/safe.go must map cleanly")
		require.False(t, sawSecret, "unsafe OldPath pkg/secret.go must never leak into ChangedSymbols")
		for _, fr := range outUnsafeOld.FileRisk {
			require.NotContains(t, fr.File, "secret.go", "unsafe OldPath must never appear in FileRisk")
		}

		// 1b. Plain diff -u with external /tmp/before.go OldPath and safe pkg/safe.go NewPath:
		// Tier 2a must map pkg/safe.go cleanly and NEVER query /tmp/before.go in the graph.
		spy := &spyGraphReader{Reader: srv.graph}
		spyCtx := withRequestView(t.Context(), &requestView{
			reader:   spy,
			viewRoot: dir,
		})
		extOldDiff := strings.Join([]string{
			"--- /tmp/before.go\t2026-01-01 00:00:00 +0000",
			"+++ pkg/safe.go\t2026-01-02 00:00:00 +0000",
			"@@ -3,3 +3,3 @@ package pkg",
			" func Safe() int {",
			"-\treturn 1",
			"+\treturn 3",
			" }",
			"",
		}, "\n")
		outExtOld := decodeReviewPackDiff(t, callReviewPackCtx(t, spyCtx, srv, map[string]any{"diff": extOldDiff}))
		require.NotNil(t, outExtOld.Checks)
		require.Equal(t, review.CheckRan, outExtOld.Checks.Impact.Status)
		var sawSafeExt bool
		for _, cs := range outExtOld.ChangedSymbols {
			if cs.Name == "Safe" {
				sawSafeExt = true
			}
		}
		require.True(t, sawSafeExt, "pkg/safe.go symbols must map cleanly under diff -u /tmp/before.go pkg/safe.go")
		for _, q := range spy.snapshot() {
			require.NotContains(t, q, "/tmp/before.go", "external OldPath /tmp/before.go must never be queried in the graph")
		}

		// 2a. 0-hunk rename from indexed pkg/old.go to unsafe ../../evil.go:
		// SkipGraphJoin suppresses vanished symbols, so impact MUST be CheckSkipped and escalate to REVIEW.
		renUnsafeNew := strings.Join([]string{
			"diff --git a/pkg/old.go b/../../evil.go",
			"similarity index 100%",
			"rename from pkg/old.go",
			"rename to ../../evil.go",
			"",
		}, "\n")
		outRenUnsafeNew := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": renUnsafeNew}))
		require.NotNil(t, outRenUnsafeNew.Checks)
		require.Equal(t, review.CheckSkipped, outRenUnsafeNew.Checks.Impact.Status)
		require.Equal(t, "REVIEW", outRenUnsafeNew.Verdict, "0-hunk rename with unsafe NewPath must escalate to REVIEW, never APPROVE")

		// 2b. Symmetric 0-hunk rename from unsafe ../../evil.go to indexed pkg/new.go:
		// impact MUST be CheckSkipped and escalate to REVIEW.
		renUnsafeOld := strings.Join([]string{
			"diff --git a/../../evil.go b/pkg/new.go",
			"similarity index 100%",
			"rename from ../../evil.go",
			"rename to pkg/new.go",
			"",
		}, "\n")
		outRenUnsafeOld := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": renUnsafeOld}))
		require.NotNil(t, outRenUnsafeOld.Checks)
		require.Equal(t, review.CheckSkipped, outRenUnsafeOld.Checks.Impact.Status)
		require.Equal(t, "REVIEW", outRenUnsafeOld.Verdict, "0-hunk rename with unsafe OldPath must escalate to REVIEW, never APPROVE")

		// 2c. Hunked rename from indexed pkg/old.go to unsafe ../../evil.go matching pkg/old.go (Tier 2a):
		// SkipGraphJoin suppresses vanished symbols, so impact MUST NOT report CheckRan.
		renHunkedUnsafeNew := strings.Join([]string{
			"diff --git a/pkg/old.go b/../../evil.go",
			"similarity index 80%",
			"rename from pkg/old.go",
			"rename to ../../evil.go",
			"--- a/pkg/old.go",
			"+++ b/../../evil.go",
			"@@ -3,3 +3,3 @@ package pkg",
			" func OldFn() int {",
			"-\treturn 1",
			"+\treturn 9",
			" }",
			"",
		}, "\n")
		outRenHunked := decodeReviewDiff(t, callReview(t, srv, map[string]any{"diff": renHunkedUnsafeNew}))
		require.NotNil(t, outRenHunked.Checks)
		require.Equal(t, review.CheckRan, outRenHunked.Checks.Rulepack.Status)
		require.Equal(t, review.CheckSkipped, outRenHunked.Checks.Impact.Status, "hunked rename with unsafe NewPath must never claim impact: ran while SkipGraphJoin suppresses vanished")
	})
}

type spyGraphReader struct {
	graph.Reader
	mu      sync.Mutex
	queried []string
}

func (s *spyGraphReader) record(k string) {
	s.mu.Lock()
	s.queried = append(s.queried, k)
	s.mu.Unlock()
}

func (s *spyGraphReader) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.queried))
	copy(out, s.queried)
	return out
}

func (s *spyGraphReader) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	for _, id := range ids {
		s.record(id)
	}
	return graph.ReadImpactEdges(ctx, s.Reader, ids, q)
}

func (s *spyGraphReader) GetNode(id string) *graph.Node {
	s.record(id)
	return s.Reader.GetNode(id)
}

func (s *spyGraphReader) GetFileNodes(filePath string) []*graph.Node {
	s.record(filePath)
	return s.Reader.GetFileNodes(filePath)
}

// ReadConstantValueProjectionContext forwards the file-version read review
// uses to gate Tier 2 symbol coordinates, recording each file it asks about.
func (s *spyGraphReader) ReadConstantValueProjectionContext(ctx context.Context, ids []string, files []graph.ConstantFileKey) (graph.ConstantValueProjection, error) {
	for _, f := range files {
		s.record(f.FilePath)
	}
	return s.Reader.(graph.ConstantValueProjectionReader).ReadConstantValueProjectionContext(ctx, ids, files)
}

func TestReviewDiff_ReviewPackPostReviewCritiqueAndGCX(t *testing.T) {
	t.Run("review_pack_tier2a_line_shifted_hunk_single_pack_and_gcx_budget", func(t *testing.T) {
		baseSrc := "package pkg\n\nfunc Top() {}\n\nfunc Shifted(v any) error {\n\treturn nil\n}\n"
		dir := initReviewDiffGitRepo(t, map[string]string{"pkg/s.go": baseSrc})
		srv := indexedSiblingServer(t, dir)

		// Unapplied Tier 2a diff inserts 2 lines above Shifted and adds an error check inside Shifted.
		shiftedDiff := strings.Join([]string{
			"diff --git a/pkg/s.go b/pkg/s.go",
			"--- a/pkg/s.go",
			"+++ b/pkg/s.go",
			"@@ -1,3 +1,5 @@",
			" package pkg",
			"+// added1",
			"+// added2",
			" ",
			" func Top() {}",
			"@@ -5,3 +7,4 @@ func Top() {}",
			" func Shifted(v any) error {",
			"+\tif err != nil { return err }",
			" \treturn nil",
			" }",
			"",
		}, "\n")

		llmCalls := 0
		srv.reviewLLMGenWithUsageOverride = func() review.LLMGenWithUsage {
			return func(_ context.Context, _ string, _ int) (string, llm.TokenUsage, error) {
				llmCalls++
				return "[]", llm.TokenUsage{InputTokens: 10, OutputTokens: 2}, nil
			}
		}
		t.Cleanup(func() { srv.reviewLLMGenWithUsageOverride = nil })

		out := decodeReviewPackDiff(t, callReviewPack(t, srv, map[string]any{
			"diff":         shiftedDiff,
			"use_llm":      true,
			"include_pack": true,
		}))
		require.Equal(t, 1, llmCalls)
		require.NotNil(t, out.Pack)
		require.NotNil(t, out.Checks)
		require.Equal(t, review.CheckRan, out.Checks.Rulepack.Status)
		require.Equal(t, review.CheckRan, out.Checks.Impact.Status)

		var foundShifted bool
		for _, cs := range out.ChangedSymbols {
			if cs.Name == "Shifted" {
				foundShifted = true
				require.Equal(t, review.ClassFix, cs.Class, "line-shifted Tier 2a SymbolHunk must feed ClassifyChange accurately")
			}
		}
		require.True(t, foundShifted)

		// GCX encoding: metaKV on .summary AND non-tail .checks section when partial/skipped survives max_bytes trimming!
		partialDiff := "diff --git a/off.go b/off.go\n--- a/off.go\n+++ b/off.go\n@@ -20,2 +20,3 @@\n \t_ = 1\n+\ts := v.(string)\n \t_ = s\n"
		gcxRev := callReview(t, srv, map[string]any{"diff": partialDiff, "format": "gcx", "max_bytes": float64(260)})
		require.False(t, gcxRev.IsError)
		gcxText := toolText(gcxRev)
		require.Contains(t, gcxText, "rulepack=partial")
		require.Contains(t, gcxText, "impact=skipped")
		require.Contains(t, gcxText, "GCX1 tool=review.checks")

		gcxPack := callReviewPack(t, srv, map[string]any{"diff": partialDiff, "format": "gcx", "max_bytes": float64(360)})
		require.False(t, gcxPack.IsError)
		gcxPackText := toolText(gcxPack)
		require.Contains(t, gcxPackText, "rulepack=partial")
		require.Contains(t, gcxPackText, "GCX1 tool=review_pack.checks")
	})

	t.Run("post_review_dry_run_and_critique_review_on_pasted_diff", func(t *testing.T) {
		srv := critiqueTestServer(t)
		diff := strings.Join([]string{
			"diff --git a/pkg/w.go b/pkg/w.go",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/pkg/w.go",
			"@@ -0,0 +1,6 @@",
			"+package pkg",
			"+",
			"+func W(v any) string {",
			"+\ts := v.(string)",
			"+\treturn s",
			"+}",
			"",
		}, "\n")

		// post_review dry_run finds the rulepack bug on pasted diff.
		postReq := mcplib.CallToolRequest{}
		postReq.Params.Arguments = map[string]any{
			"number":  float64(99),
			"dry_run": true,
			"diff":    diff,
		}
		postRes, err := srv.handlePostReview(t.Context(), postReq)
		require.NoError(t, err)
		require.False(t, postRes.IsError, "post_review errored: %s", toolText(postRes))
		var postOut struct {
			Total int `json:"total"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(postRes)), &postOut))
		require.Equal(t, 1, postOut.Total, "post_review must run deterministic rulepack on pasted diff")

		// critique_review derives the rulepack finding on pasted diff and grounds on it.
		var sawDiffInPrompt bool
		srv.critiqueLLMGenOverride = func() review.LLMGen {
			return func(_ context.Context, prompt string, _ int) (string, error) {
				if strings.Contains(prompt, "v.(string)") {
					sawDiffInPrompt = true
				}
				return "[]", nil
			}
		}
		t.Cleanup(func() { srv.critiqueLLMGenOverride = nil })
		critReq := mcplib.CallToolRequest{}
		critReq.Params.Arguments = map[string]any{"diff": diff}
		critRes, err := srv.handleCritiqueReview(t.Context(), critReq)
		require.NoError(t, err)
		critOut := decodeCritique(t, critRes)
		require.Equal(t, 1, critOut.Total)
		require.True(t, sawDiffInPrompt)

		// critique_review with a blank diff on a dirty git repo reads the working tree.
		dirtyDir, dirtyFile := reviewGitRepo(t)
		dirtySrv := indexedSiblingServer(t, dirtyDir)
		require.NoError(t, os.WriteFile(filepath.Join(dirtyDir, dirtyFile), []byte("package svc\n\nfunc Load() error { return nil }\n"), 0o644))
		var emptyPrompt string
		dirtySrv.critiqueLLMGenOverride = func() review.LLMGen {
			return func(_ context.Context, prompt string, _ int) (string, error) {
				emptyPrompt = prompt
				return "[]", nil
			}
		}
		t.Cleanup(func() { dirtySrv.critiqueLLMGenOverride = nil })
		emptyCritReq := mcplib.CallToolRequest{}
		emptyCritReq.Params.Arguments = map[string]any{"findings": critiqueFindingsJSON, "diff": ""}
		emptyCritRes, err := dirtySrv.handleCritiqueReview(t.Context(), emptyCritReq)
		require.NoError(t, err)
		require.False(t, emptyCritRes.IsError)
		require.Contains(t, emptyPrompt, "diff --git", "a blank diff must fall back to the working-tree changeset")
	})
}
