//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// diffScopeFixture has one changed file per scope: feature.go in the last
// commit, staged.go in the index and draft.go in the working tree.
func diffScopeFixture(t *testing.T) *Server {
	t.Helper()
	dir, run, write := initDiffBudgetRepo(t)
	write("feature.go", "package p\n\nfunc Feature() int { return 1 }\n")
	write("draft.go", "package p\n\nfunc Draft() int { return 1 }\n")
	run("add", ".")
	run("commit", "-m", "base")
	write("feature.go", "package p\n\nfunc Feature() int { return 2 }\n")
	run("commit", "-am", "feature")
	write("staged.go", "package p\n\nfunc Staged() {}\n")
	run("add", "staged.go")
	write("draft.go", "package p\n\nfunc Draft() int { return 2 }\n")
	return indexedSiblingServer(t, dir)
}

func TestBaseRefSelectsCompare(t *testing.T) {
	srv := diffScopeFixture(t)
	for _, op := range []struct{ facade, operation string }{
		{"change", "detect"}, {"review", "run"}, {"review", "pack"}, {"review", "pr_context"},
	} {
		call := func(t *testing.T, scope string, options map[string]any) *mcplib.CallToolResult {
			t.Helper()
			args := map[string]any{
				"operation": op.operation, "options": options, "output": map[string]any{"format": "json"},
			}
			if scope != "" {
				args["source"] = map[string]any{"scope": scope}
			}
			res, err := srv.handleFacade(t.Context(), op.facade, makeReq(op.facade, args))
			require.NoError(t, err)
			return res
		}
		for _, tc := range []struct {
			name, scope string
			options     map[string]any
			want        string
		}{
			{"base ref alone", "", map[string]any{"base_ref": "HEAD^"}, "feature.go"},
			{"padded ref", "", map[string]any{"base_ref": " HEAD^\t"}, "feature.go"},
			{"explicit compare", "compare", map[string]any{"base_ref": "HEAD^"}, "feature.go"},
			{"no ref", "", map[string]any{}, "draft.go"},
			{"blank ref", "", map[string]any{"base_ref": " \t "}, "draft.go"},
			{"blank ref with staged scope", "staged", map[string]any{"base_ref": " "}, "staged.go"},
		} {
			t.Run(op.operation+"/"+tc.name, func(t *testing.T) {
				res := call(t, tc.scope, tc.options)
				require.False(t, res.IsError, toolText(res))
				require.Equal(t, []string{tc.want}, diffScopeFiles(t, res))
			})
		}
		for _, scope := range []string{"unstaged", "staged", "all"} {
			t.Run(op.operation+"/conflict with "+scope, func(t *testing.T) {
				res := call(t, scope, map[string]any{"base_ref": "HEAD^"})
				require.True(t, res.IsError, toolText(res))
				require.Contains(t, toolText(res), "base_ref requires scope=compare")
			})
		}
		if op.facade == "review" {
			t.Run(op.operation+"/base wins over a conflict", func(t *testing.T) {
				res := call(t, "staged", map[string]any{"base": "HEAD^", "base_ref": "main"})
				require.False(t, res.IsError, toolText(res))
				require.Equal(t, []string{"feature.go"}, diffScopeFiles(t, res))
			})
		}
	}
}

// diffScopeFiles lists the files an answer covers: changed_files, or the risk
// ranking for the operations that report only that.
func diffScopeFiles(t *testing.T, res *mcplib.CallToolResult) []string {
	t.Helper()
	var out struct {
		ChangedFiles []string `json:"changed_files"`
		FileRisk     []struct {
			File string `json:"file"`
		} `json:"file_risk"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
	files := out.ChangedFiles
	if len(files) == 0 {
		for _, row := range out.FileRisk {
			files = append(files, row.File)
		}
	}
	return files
}

func TestSourcesOtherThanGitIgnoreAScopeConflict(t *testing.T) {
	srv := diffScopeFixture(t)
	conflict := func(extra map[string]any) map[string]any {
		extra["scope"], extra["base_ref"], extra["format"] = "staged", "HEAD^", "json"
		return extra
	}
	const pasted = "diff --git a/x.go b/x.go\nnew file mode 100644\n--- /dev/null\n+++ b/x.go\n@@ -0,0 +1,2 @@\n+package x\n+var Added = 1\n"
	for name, res := range map[string]*mcplib.CallToolResult{
		"review":            callReview(t, srv, conflict(map[string]any{"diff": pasted})),
		"review_pack":       callReviewPack(t, srv, conflict(map[string]any{"diff": pasted})),
		"pr_review_context": callPRReviewContext(t, srv, t.Context(), conflict(map[string]any{"ids": "feature.go::Feature"})),
	} {
		require.False(t, res.IsError, "%s: %s", name, toolText(res))
	}
}

func TestRequestDiffScopeKeepsSavedScopeNames(t *testing.T) {
	scope, _, err := requestDiffScope(makeReq("review", map[string]any{"scope": "payments"}))
	require.NoError(t, err)
	require.Equal(t, "payments", scope)

	// The saved scope still narrows the repositories; the ref picks the diff.
	scope, baseRef, err := requestDiffScope(makeReq("review", map[string]any{"scope": "payments", "base_ref": "HEAD^"}))
	require.NoError(t, err)
	require.Equal(t, "compare", scope)
	require.Equal(t, "HEAD^", baseRef)
}

func TestDetectTargetCarriesTheResolvedScope(t *testing.T) {
	srv := diffScopeFixture(t)
	target, err := srv.resolveDetectTarget(t.Context(), makeReq("detect_changes", map[string]any{"base_ref": "HEAD^"}))
	require.NoError(t, err)
	require.Equal(t, "compare", target.scope, "an answer_deadline partial reports this scope")
	require.Equal(t, "HEAD^", target.baseRef)
}
