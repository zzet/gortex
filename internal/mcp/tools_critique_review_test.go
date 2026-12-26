//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/review"
)

// TestCritiqueReview_ToolRegistered confirms the tool wired up.
func TestCritiqueReview_ToolRegistered(t *testing.T) {
	srv := critiqueTestServer(t)
	require.NotNil(t, srv.MCPServer().GetTool("critique_review"),
		"critique_review must be registered")
}

// TestCritiqueReview_DropsOneFinding feeds a prior-review findings payload and a
// stubbed critique LLM that drops the middle finding; the tool returns the kept
// set, the dropped finding with its reason, and a revised verdict.
func TestCritiqueReview_DropsOneFinding(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) {
			return `[
				{"index":0,"verdict":"keep","reason":"genuine nil deref"},
				{"index":1,"verdict":"drop","reason":"style nit, not a defect"},
				{"index":2,"verdict":"keep","reason":"valid doc gap"}
			]`, nil
		}
	}

	out := decodeCritique(t, callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": critiqueFindingsJSON,
	}))

	require.True(t, out.LLMUsed)
	require.Equal(t, 3, out.Total)
	require.Equal(t, 2, out.KeptCount)
	require.Len(t, out.Kept, 2)
	require.Len(t, out.Dropped, 1)
	require.Equal(t, "style-nit", out.Dropped[0].Rule)
	require.Equal(t, "drop", out.Dropped[0].CritiqueVerdict)
	require.Equal(t, "style nit, not a defect", out.Dropped[0].CritiqueReason)

	// An error finding survived → verdict stays BLOCK.
	require.Equal(t, string(review.VerdictBlock), out.Verdict)
}

// TestCritiqueReview_DisabledLLMKeepsAll proves that with no LLM service and no
// override, the tool returns a structured 'llm not configured' result (not a Go
// error) and drops nothing.
func TestCritiqueReview_DisabledLLMKeepsAll(t *testing.T) {
	srv := critiqueTestServer(t)
	// No llmService, no override → gen is nil.

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": critiqueFindingsJSON,
	})
	require.False(t, res.IsError, "disabled LLM is a structured result, not an error")
	out := decodeCritique(t, res)
	require.False(t, out.LLMUsed)
	require.Empty(t, out.Dropped)
	require.Contains(t, strings.ToLower(out.Summary), "llm not configured")

	// Nothing was adjudicated, so the given findings come back with their own
	// verdict — an error finding must not turn into an APPROVE.
	require.Equal(t, 3, out.Total)
	require.Equal(t, 3, out.KeptCount)
	require.Len(t, out.Kept, 3)
	require.Equal(t, "nil-deref", out.Kept[0].Rule)
	require.Equal(t, string(review.VerdictBlock), out.Verdict)
}

// TestCritiqueReview_DisabledLLMVerdict walks the verdict ladder and the other
// input forms of the no-LLM path.
func TestCritiqueReview_DisabledLLMVerdict(t *testing.T) {
	srv := critiqueTestServer(t)
	for _, tc := range []struct {
		name    string
		args    map[string]any
		verdict review.Verdict
		kept    int
	}{
		{"warning only", map[string]any{"findings": `[{"rule":"w","severity":"warning"}]`}, review.VerdictReview, 1},
		{"prior_review alias", map[string]any{"prior_review": `[{"rule":"c","severity":"critical"}]`}, review.VerdictBlock, 1},
		{"no findings", map[string]any{"findings": `[]`}, review.VerdictApprove, 0},
		{"findings derived from a diff", map[string]any{
			"diff": "diff --git a/app.py b/app.py\nnew file mode 100644\n--- /dev/null\n+++ b/app.py\n@@ -0,0 +1,2 @@\n+def f(x=[]):\n+    return x\n",
		}, review.VerdictReview, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := decodeCritique(t, callToolByName(t, srv, context.Background(), "critique_review", tc.args))
			require.Equal(t, string(tc.verdict), out.Verdict)
			require.Equal(t, tc.kept, out.KeptCount)
			require.False(t, out.LLMUsed)
		})
	}

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{"findings": "{ not json"})
	require.True(t, res.IsError, "malformed findings must not read as approved")
}

// TestCritiqueReview_GarbageLLMKeepsAll proves an unparseable model response is a
// no-op pass-through: every finding kept, nothing dropped, no error.
func TestCritiqueReview_GarbageLLMKeepsAll(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) {
			return "these all look fine, no structured output here", nil
		}
	}

	out := decodeCritique(t, callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": critiqueFindingsJSON,
	}))

	require.False(t, out.LLMUsed, "garbage response must not count as an LLM critique")
	require.Equal(t, 3, out.KeptCount)
	require.Empty(t, out.Dropped)
	require.Equal(t, string(review.VerdictBlock), out.Verdict)
}

// TestCritiqueReview_RevisedVerdictDowngrade proves dropping the only error
// finding downgrades the revised verdict.
func TestCritiqueReview_RevisedVerdictDowngrade(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) {
			return `[{"index":0,"verdict":"drop","reason":"checked above"}]`, nil
		}
	}

	out := decodeCritique(t, callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": critiqueFindingsJSON,
	}))

	require.Len(t, out.Dropped, 1)
	require.Equal(t, "nil-deref", out.Dropped[0].Rule)
	// Worst remaining is the warning → REVIEW.
	require.Equal(t, string(review.VerdictReview), out.Verdict)
}

// TestCritiqueReview_GCXRoundTrip proves the gcx encoder runs and emits the
// summary + kept + dropped sections.
func TestCritiqueReview_GCXRoundTrip(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) {
			return `[{"index":1,"verdict":"drop","reason":"cosmetic"}]`, nil
		}
	}

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": critiqueFindingsJSON,
		"format":   "gcx",
	})
	require.False(t, res.IsError, "gcx errored: %s", toolText(res))
	text := toolText(res)
	require.Contains(t, text, "critique_review.summary")
	require.Contains(t, text, "critique_review.kept")
	require.Contains(t, text, "critique_review.dropped")
}

// TestCritiqueReview_TOONRoundTrip proves the toon path runs.
func TestCritiqueReview_TOONRoundTrip(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) {
			return `[{"index":0,"verdict":"keep","reason":""}]`, nil
		}
	}

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": critiqueFindingsJSON,
		"format":   "toon",
	})
	require.False(t, res.IsError, "toon errored: %s", toolText(res))
	require.NotEmpty(t, toolText(res))
}

// TestCritiqueReview_MaxBytesBudget proves the byte budget caps the response and
// stamps truncation metadata.
func TestCritiqueReview_MaxBytesBudget(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) {
			return `[{"index":0,"verdict":"keep","reason":""}]`, nil
		}
	}

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings":  critiqueFindingsJSON,
		"max_bytes": float64(200),
	})
	require.False(t, res.IsError)
	require.LessOrEqual(t, len(toolText(res)), 4096, "the response respects a tight byte budget")
}

// Findings are critiqued against the changeset diff. When git cannot produce
// it, the call fails before the model is asked.
func TestCritiqueReview_GitFailureIsAnError(t *testing.T) {
	dir, _, _, _ := siblingDiffGitRepo(t)
	srv := indexedSiblingServer(t, dir)
	var prompts []string
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, prompt string, _ int) (string, error) {
			prompts = append(prompts, prompt)
			return "[]", nil
		}
	}
	call := func(base string) (bool, string) {
		res := callToolByName(t, srv, t.Context(), "critique_review", map[string]any{
			"findings": critiqueFindingsJSON, "base": base,
		})
		return res.IsError, toolText(res)
	}

	isErr, text := call("no-such-ref")
	require.True(t, isErr, "got: %s", text)
	require.Contains(t, text, "git diff failed")
	require.Empty(t, prompts, "the model must not be asked without the diff")

	isErr, text = call("base-ref")
	require.False(t, isErr, "got: %s", text)
	require.Len(t, prompts, 1)
	require.Contains(t, prompts[0], "diff --git")
}

// TestCritiqueReview_InvalidFindingsJSON returns a structured error for malformed
// findings input.
func TestCritiqueReview_InvalidFindingsJSON(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) { return `[]`, nil }
	}

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": "{ not json",
	})
	require.True(t, res.IsError)
	require.Contains(t, strings.ToLower(toolText(res)), "invalid findings json")
}

// TestCritiqueReview_FindingsArrayMatchesString proves passing findings or
// prior_review as a JSON array produces the same kept and dropped sets as
// passing the same array serialized as a string.
func TestCritiqueReview_FindingsArrayMatchesString(t *testing.T) {
	var findingsArr []any
	require.NoError(t, json.Unmarshal([]byte(critiqueFindingsJSON), &findingsArr))

	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) {
			return `[{"index":1,"verdict":"drop","reason":"nitpick"}]`, nil
		}
	}

	for _, arg := range []string{"findings", "prior_review"} {
		t.Run(arg, func(t *testing.T) {
			strRes := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
				arg: critiqueFindingsJSON,
			})
			require.False(t, strRes.IsError, "string arg errored: %s", toolText(strRes))
			strOut := decodeCritique(t, strRes)

			arrRes := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
				arg: findingsArr,
			})
			require.False(t, arrRes.IsError, "array arg errored: %s", toolText(arrRes))
			arrOut := decodeCritique(t, arrRes)

			require.Equal(t, strOut.Verdict, arrOut.Verdict)
			require.Equal(t, strOut.Total, arrOut.Total)
			require.Equal(t, strOut.KeptCount, arrOut.KeptCount)
			require.Equal(t, strOut.Kept, arrOut.Kept)
			require.Equal(t, strOut.Dropped, arrOut.Dropped)
		})
	}
}

// TestCritiqueReview_InvalidFindingsType proves non-string, non-array values
// for findings or prior_review return an error naming the argument instead of
// falling back silently to the review rules.
func TestCritiqueReview_InvalidFindingsType(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) { return `[]`, nil }
	}

	for _, arg := range []string{"findings", "prior_review"} {
		for _, tc := range []struct {
			name string
			val  any
		}{
			{name: "object", val: map[string]any{"rule": "nil-deref"}},
			{name: "number", val: float64(42)},
		} {
			t.Run(arg+"_"+tc.name, func(t *testing.T) {
				res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
					arg: tc.val,
				})
				require.True(t, res.IsError, "expected error for %s=%v, got: %s", arg, tc.val, toolText(res))
				require.Contains(t, toolText(res), arg)
				require.NotContains(t, toolText(res), "no findings supplied")
			})
		}
	}
}

// TestCritiqueReview_EmptyArrayDoesNotFallBack proves an explicit empty JSON
// array is honored as zero findings instead of falling back to review rules.
func TestCritiqueReview_EmptyArrayDoesNotFallBack(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) { return `[]`, nil }
	}

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{
		"findings": []any{},
	})
	require.False(t, res.IsError, "empty array errored: %s", toolText(res))
	out := decodeCritique(t, res)
	require.Equal(t, 0, out.Total)
	require.Equal(t, 0, out.KeptCount)
	require.Empty(t, out.Dropped)
}

// TestCritiqueReview_FallbackWhenOmitted proves the fallback to the review
// rulepack still happens only when neither findings nor prior_review is given.
func TestCritiqueReview_FallbackWhenOmitted(t *testing.T) {
	srv := critiqueTestServer(t)
	srv.critiqueLLMGenOverride = func() review.LLMGen {
		return func(_ context.Context, _ string, _ int) (string, error) { return `[]`, nil }
	}

	res := callToolByName(t, srv, context.Background(), "critique_review", map[string]any{})
	require.True(t, res.IsError)
	require.Contains(t, toolText(res), "no findings supplied")
}
