package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// cannedReviewJSON is a representative review-tool response: a BLOCK verdict with
// two line-anchored findings across two files plus a per-file risk ranking.
const cannedReviewJSON = `{
  "verdict": "BLOCK",
  "summary": "BLOCK: 2 finding(s) across 2 changed file(s)",
  "total": 2,
  "comments": [
    {"file":"internal/svc/handler.go","line":7,"severity":"error","message":"inverted error check","rule":"go-inverted-err-check","category":"go-inverted-err-check","source":"rulepack"},
    {"file":"internal/svc/loop.go","line":12,"severity":"warning","message":"query in loop","rule":"go-loop-query-call","category":"go-loop-query-call","source":"rulepack"}
  ],
  "file_risk": [
    {"file":"internal/svc/handler.go","risk":"high","findings":1,"affected":8,"inferred_count":2,"unverified_parameter_type":true},
    {"file":"internal/svc/loop.go","risk":"medium","findings":1}
  ],
  "stats": {"rulepack":2,"llm":0,"total":2}
}`

// newReviewTestCmd builds a fresh review command bound to a buffer, mirroring the
// real init() wiring so flag defaults match production.
func newReviewTestCmd(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	// Reset the package-level flag state to defaults so tests don't leak.
	reviewScope = "unstaged"
	reviewBase = ""
	reviewDiff = ""
	reviewUseLLM = false
	reviewFormat = "text"
	reviewAudience = "human"
	reviewRepo = ""
	reviewPost = false
	reviewPR = 0
	reviewConfirmPublic = false
	reviewDryRun = false

	buf := &bytes.Buffer{}
	cmd := &cobra.Command{Use: "review", RunE: runReview}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	return cmd, buf
}

// TestReviewCLI_RendersVerdictAndFindings asserts the text renderer prints the
// verdict, the per-file risk, and the line-anchored findings grouped by file.
func TestReviewCLI_RendersVerdictAndFindings(t *testing.T) {
	orig := reviewDaemonTool
	t.Cleanup(func() { reviewDaemonTool = orig })

	var gotTool string
	var gotArgs map[string]any
	reviewDaemonTool = func(repoPath, tool string, args map[string]any) (json.RawMessage, error) {
		gotTool = tool
		gotArgs = args
		return json.RawMessage(cannedReviewJSON), nil
	}

	cmd, buf := newReviewTestCmd(t)
	reviewBase = "main"
	require.NoError(t, runReview(cmd, nil))

	require.Equal(t, "review", gotTool, "the CLI must call the daemon review tool")
	require.Equal(t, "main", gotArgs["base"], "the --base flag must reach the tool args")
	require.Equal(t, "json", gotArgs["format"], "the CLI requests JSON so it can render locally")

	out := buf.String()
	require.Contains(t, out, "Verdict: BLOCK")
	require.Contains(t, out, "BLOCK: 2 finding(s)")
	// Per-file risk section.
	require.Contains(t, out, "File risk:")
	require.Contains(t, out, "high")
	require.Contains(t, out, "internal/svc/handler.go")
	require.Contains(t, out, "8 affected (2 inferred from parameter types; callers not followed)")
	// Line-anchored findings, grouped per file.
	require.Contains(t, out, "L7")
	require.Contains(t, out, "inverted error check")
	require.Contains(t, out, "L12")
	require.Contains(t, out, "query in loop")
	// Files are rendered in sorted order: handler.go before loop.go.
	require.Less(t, strings.Index(out, "handler.go"), strings.Index(out, "loop.go"))
}

// TestReviewCLI_AudienceAgent asserts --audience agent renders the terse,
// machine-first summary (one-line VERDICT, compact finding lines, a cost line)
// instead of the readable per-file packet.
func TestReviewCLI_AudienceAgent(t *testing.T) {
	orig := reviewDaemonTool
	t.Cleanup(func() { reviewDaemonTool = orig })
	reviewDaemonTool = func(string, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(cannedReviewJSON), nil
	}

	cmd, buf := newReviewTestCmd(t)
	reviewAudience = "agent"
	require.NoError(t, runReview(cmd, nil))

	out := buf.String()
	// Terse one-line verdict with the severity histogram.
	require.True(t, strings.HasPrefix(out, "VERDICT: block (1 error, 1 warning)\n"),
		"agent audience must lead with the terse VERDICT line, got:\n%s", out)
	// Compact per-finding lines: file:line severity rule — message.
	require.Contains(t, out, "internal/svc/handler.go:7 error go-inverted-err-check — inverted error check")
	require.Contains(t, out, "internal/svc/loop.go:12 warning go-loop-query-call — query in loop")
	// A cost line is always present (zero block when the wire carries no cost).
	require.Contains(t, out, "cost: in=0 out=0")
	// The readable human packet markers must NOT appear.
	require.NotContains(t, out, "Verdict: BLOCK")
	require.NotContains(t, out, "File risk:")
	require.NotContains(t, out, "Findings (")
}

// TestReviewCLI_FormatJSON asserts --format json round-trips the structured
// report verbatim (re-indented but field-preserving).
func TestReviewCLI_FormatJSON(t *testing.T) {
	orig := reviewDaemonTool
	t.Cleanup(func() { reviewDaemonTool = orig })
	reviewDaemonTool = func(string, string, map[string]any) (json.RawMessage, error) {
		return json.RawMessage(cannedReviewJSON), nil
	}

	cmd, buf := newReviewTestCmd(t)
	reviewFormat = "json"
	require.NoError(t, runReview(cmd, nil))

	var got map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got), "JSON output must round-trip")
	require.Equal(t, "BLOCK", got["verdict"])
	comments, ok := got["comments"].([]any)
	require.True(t, ok)
	require.Len(t, comments, 2)
}

// TestReviewCLI_DiffFlag feeds a pasted diff from a file and asserts it reaches
// the tool args as `diff`.
func TestReviewCLI_DiffFlag(t *testing.T) {
	orig := reviewDaemonTool
	t.Cleanup(func() { reviewDaemonTool = orig })

	var gotArgs map[string]any
	reviewDaemonTool = func(_, _ string, args map[string]any) (json.RawMessage, error) {
		gotArgs = args
		return json.RawMessage(cannedReviewJSON), nil
	}

	diffFile := t.TempDir() + "/change.diff"
	require.NoError(t, os.WriteFile(diffFile, []byte("diff --git a/x b/x\n+added\n"), 0o644))

	cmd, _ := newReviewTestCmd(t)
	reviewDiff = diffFile
	require.NoError(t, runReview(cmd, nil))
	require.Equal(t, "diff --git a/x b/x\n+added\n", gotArgs["diff"])
}

// TestReviewCLI_DiffFromStdin reads the pasted diff from stdin via "-".
func TestReviewCLI_DiffFromStdin(t *testing.T) {
	orig := reviewDaemonTool
	t.Cleanup(func() { reviewDaemonTool = orig })

	var gotArgs map[string]any
	reviewDaemonTool = func(_, _ string, args map[string]any) (json.RawMessage, error) {
		gotArgs = args
		return json.RawMessage(cannedReviewJSON), nil
	}

	cmd, _ := newReviewTestCmd(t)
	cmd.SetIn(strings.NewReader("diff --git a/y b/y\n+from-stdin\n"))
	reviewDiff = "-"
	require.NoError(t, runReview(cmd, nil))
	require.Equal(t, "diff --git a/y b/y\n+from-stdin\n", gotArgs["diff"])
}

// TestReviewCLI_PostRelaysToPostReview asserts --post relays to the post_review
// daemon tool with the PR number and the public-confirmation / dry-run flags.
func TestReviewCLI_PostRelaysToPostReview(t *testing.T) {
	orig := reviewDaemonTool
	t.Cleanup(func() { reviewDaemonTool = orig })

	var gotTool string
	var gotArgs map[string]any
	reviewDaemonTool = func(_, tool string, args map[string]any) (json.RawMessage, error) {
		gotTool = tool
		gotArgs = args
		return json.RawMessage(`{"posted":2,"skipped":0,"redacted":1,"dry_run":true}`), nil
	}

	cmd, _ := newReviewTestCmd(t)
	reviewPost = true
	reviewPR = 42
	reviewBase = "main"
	reviewConfirmPublic = true
	reviewDryRun = true
	require.NoError(t, runReview(cmd, nil))

	require.Equal(t, "post_review", gotTool, "--post must call the post_review daemon tool")
	require.Equal(t, 42, gotArgs["number"])
	require.Equal(t, "main", gotArgs["base"])
	require.Equal(t, true, gotArgs["confirm_public"])
	require.Equal(t, true, gotArgs["dry_run"])
}

// TestReviewCLI_PostRequiresPRNumber asserts --post without --pr is an error and
// never relays to the daemon.
func TestReviewCLI_PostRequiresPRNumber(t *testing.T) {
	orig := reviewDaemonTool
	t.Cleanup(func() { reviewDaemonTool = orig })

	called := false
	reviewDaemonTool = func(_, _ string, _ map[string]any) (json.RawMessage, error) {
		called = true
		return nil, nil
	}

	cmd, _ := newReviewTestCmd(t)
	reviewPost = true
	reviewPR = 0
	err := runReview(cmd, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--pr")
	require.False(t, called, "must not relay to the daemon without a PR number")
}

func TestReviewCLI_ChecksRenderingHumanAndAgent(t *testing.T) {
	cases := []struct {
		name        string
		payload     string
		wantHuman   []string
		forbidHuman []string
		wantAgent   []string
		forbidAgent []string
	}{
		{
			name: "ran_approve",
			payload: `{
				"verdict":"APPROVE",
				"summary":"APPROVE: no findings across 1 changed file(s)",
				"total":0,"comments":[],"file_risk":[{"file":"a.go","risk":"low","findings":0}],
				"checks":{"rulepack":{"status":"ran","files_checked":1},"impact":{"status":"ran","files_checked":1}}
			}`,
			wantHuman:   []string{"Verdict: APPROVE", "✓ No inline findings — the deterministic rulepack passed."},
			forbidHuman: []string{"Note:"},
			wantAgent:   []string{"VERDICT: approve"},
			forbidAgent: []string{"checks:"},
		},
		{
			name: "not_applicable",
			payload: `{
				"verdict":"APPROVE",
				"summary":"APPROVE: no findings across 1 changed file(s)",
				"total":0,"comments":[],"file_risk":[{"file":"README.md","risk":"low","findings":0}],
				"checks":{"rulepack":{"status":"not_applicable","reason":"no review-language files changed"},"impact":{"status":"not_applicable","reason":"no indexed code files modified"}}
			}`,
			wantHuman:   []string{"no deterministic review rules applied (no review-language files changed)"},
			forbidHuman: []string{"the deterministic rulepack passed"},
			wantAgent:   []string{"VERDICT: approve"},
			forbidAgent: []string{"checks:"},
		},
		{
			name: "partial",
			payload: `{
				"verdict":"REVIEW",
				"summary":"REVIEW: no findings across 1 changed file(s), but deterministic checks were incomplete (scanned from partial diff hunk)",
				"total":0,"comments":[],"file_risk":[{"file":"a.go","risk":"low","findings":0}],
				"checks":{"rulepack":{"status":"partial","files_skipped":1,"reason":"scanned from partial diff hunk"},"impact":{"status":"partial","files_checked":1,"files_skipped":1,"reason":"1 of 2 files not matched"}}
			}`,
			wantHuman:   []string{"Verdict: REVIEW", "! No inline findings — deterministic rulepack was incomplete (scanned from partial diff hunk); review manually.", "Note: impact analysis partial (1 of 2 files not matched)."},
			forbidHuman: []string{"the deterministic rulepack passed", "Note: deterministic rulepack"},
			wantAgent:   []string{"VERDICT: review", "checks: rulepack=partial impact=partial"},
		},
		{
			name: "skipped",
			payload: `{
				"verdict":"REVIEW",
				"summary":"REVIEW: no findings across 1 changed file(s), but deterministic checks were incomplete (file exceeds 4 MiB scan limit)",
				"total":0,"comments":[],"file_risk":[{"file":"big.go","risk":"low","findings":0}],
				"checks":{"rulepack":{"status":"skipped","files_skipped":1,"reason":"file exceeds 4 MiB scan limit"},"impact":{"status":"skipped","files_skipped":1,"reason":"off-disk diff"}}
			}`,
			wantHuman:   []string{"! No inline findings — deterministic rulepack did not run (file exceeds 4 MiB scan limit); review manually.", "Note: impact analysis skipped (off-disk diff)."},
			forbidHuman: []string{"the deterministic rulepack passed"},
			wantAgent:   []string{"VERDICT: review", "checks: rulepack=skipped impact=skipped"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := reviewDaemonTool
			t.Cleanup(func() { reviewDaemonTool = orig })
			reviewDaemonTool = func(string, string, map[string]any) (json.RawMessage, error) {
				return json.RawMessage(tc.payload), nil
			}

			cmd, buf := newReviewTestCmd(t)
			reviewAudience = "human"
			require.NoError(t, runReview(cmd, nil))
			human := buf.String()
			for _, w := range tc.wantHuman {
				require.Contains(t, human, w)
			}
			for _, f := range tc.forbidHuman {
				require.NotContains(t, human, f)
			}

			cmdA, bufA := newReviewTestCmd(t)
			reviewAudience = "agent"
			require.NoError(t, runReview(cmdA, nil))
			agent := bufA.String()
			for _, w := range tc.wantAgent {
				require.Contains(t, agent, w)
			}
			for _, f := range tc.forbidAgent {
				require.NotContains(t, agent, f)
			}
		})
	}
}

func TestReviewCLI_EmptyDiffFileAlwaysPassesDiffKey(t *testing.T) {
	emptyFile := t.TempDir() + "/empty.patch"
	require.NoError(t, os.WriteFile(emptyFile, nil, 0o644))

	t.Run("review", func(t *testing.T) {
		orig := reviewDaemonTool
		t.Cleanup(func() { reviewDaemonTool = orig })
		var gotArgs map[string]any
		reviewDaemonTool = func(_, _ string, args map[string]any) (json.RawMessage, error) {
			gotArgs = args
			return json.RawMessage(`{"verdict":"APPROVE","summary":"APPROVE: no findings across 0 changed file(s)","total":0,"comments":[],"file_risk":[]}`), nil
		}
		cmd, _ := newReviewTestCmd(t)
		reviewDiff = emptyFile
		require.NoError(t, runReview(cmd, nil))
		val, present := gotArgs["diff"]
		require.True(t, present, "--diff empty.patch must always set diff key so daemon does not fall back to --scope unstaged")
		require.Equal(t, "", val)
	})

	t.Run("post_review", func(t *testing.T) {
		orig := reviewDaemonTool
		t.Cleanup(func() { reviewDaemonTool = orig })
		var gotArgs map[string]any
		reviewDaemonTool = func(_, _ string, args map[string]any) (json.RawMessage, error) {
			gotArgs = args
			return json.RawMessage(`{"posted":0,"skipped":0,"redacted":0,"dry_run":true}`), nil
		}
		cmd, _ := newReviewTestCmd(t)
		reviewPost = true
		reviewPR = 7
		reviewDryRun = true
		reviewDiff = emptyFile
		require.NoError(t, runReview(cmd, nil))
		val, present := gotArgs["diff"]
		require.True(t, present, "--post --diff empty.patch must always set diff key")
		require.Equal(t, "", val)
	})
}
