//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// previewWaitFixture is contractWaitFixture with the target on disk, and the
// arguments of a preview that removes it.
func previewWaitFixture(t *testing.T) (s *Server, pend, publish func(), args func(wait time.Duration) map[string]any) {
	t.Helper()
	s, pend, publish = contractWaitFixture(t)
	target := s.multiIndexer.ResolveFilePath("repo/target.go")
	require.NoError(t, os.WriteFile(target, []byte("func Target() {}\n"), 0o644))
	args = func(wait time.Duration) map[string]any {
		return map[string]any{"workspace_edit": buildSingleFileEdit(target, "package repo\n\nfunc Renamed() {}\n"),
			"diagnostics": false, "require_fresh": true, "wait_deadline": time.Now().Add(wait).Format(time.RFC3339Nano)}
	}
	return s, pend, publish, args
}

func callPreviewWait(t *testing.T, s *Server, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	facade := map[string]any{"operation": "preview", "output": map[string]any{"format": "json"},
		"source": map[string]any{"workspace_edit": args["workspace_edit"]}, "options": map[string]any{"diagnostics": false}}
	for _, name := range []string{"require_fresh", "wait_deadline"} {
		if value, ok := args[name]; ok {
			facade[name] = value
		}
	}
	return callFacadeThroughMiddleware(t, s, t.Context(), "change", facade)
}

func TestPreviewEditSimulatesOnTheGraphItWaitedFor(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	s, pend, publish, args := previewWaitFixture(t)
	res := callPreviewWait(t, s, args(20*time.Second))
	requireContractFresh(t, res)
	require.Empty(t, resultJSON(t, res)["broken_callers"])

	pend()
	onFreshnessWait(s, publish)
	res = callPreviewWait(t, s, args(20*time.Second))
	meta := requireContractFresh(t, res)
	require.GreaterOrEqual(t, meta["waited_ms"], int64(freshnessPollMS), "the label must carry the wait")
	payload := resultJSON(t, res)
	require.Equal(t, true, payload["freshness"].(map[string]any)["fresh"], "the body disagrees with _meta")
	require.Len(t, payload["broken_callers"], 1, "the caller published during the wait is missing")
	require.Equal(t, "repo/late.go::LateCaller", payload["broken_callers"].([]any)[0].(map[string]any)["caller_id"])
	require.Equal(t, float64(1), payload["impact"].(map[string]any)["total_affected"])
	require.Equal(t, true, payload["complete"])
	require.NotContains(t, payload, "pending_files")
}

func TestPreviewEditClaimsNoFreshnessWithoutProof(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	t.Run("not asked for", func(t *testing.T) {
		s, pend, _, args := previewWaitFixture(t)
		plain := args(0)
		delete(plain, "require_fresh")
		delete(plain, "wait_deadline")
		require.NotContains(t, contractFreshness(t, callPreviewWait(t, s, plain)), "graph_freshness")
		pend()
		require.Equal(t, "pending", resultJSON(t, callPreviewWait(t, s, plain))["graph_freshness"])
	})
	t.Run("no healthy watcher", func(t *testing.T) {
		s, _, _, args := previewWaitFixture(t)
		s.currentWatcher().(*explicitTierWatcher).enabled = false
		requireContractNotFresh(t, callPreviewWait(t, s, args(20*time.Second)))
	})
	t.Run("graph changed after the witnesses were taken", func(t *testing.T) {
		t.Setenv("GORTEX_TOOLS", "")
		s, _, publish, args := previewWaitFixture(t)
		req := mcp.CallToolRequest{}
		req.Params.Name = "preview_edit"
		req.Params.Arguments = args(20 * time.Second)
		res, err := s.wrapToolHandler(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			publish()
			return s.handlePreviewEdit(ctx, req)
		})(t.Context(), req)
		require.NoError(t, err)
		requireContractNotFresh(t, res)
	})
	t.Run("incomplete simulation", func(t *testing.T) {
		s, _, _, args := previewWaitFixture(t)
		s.diffImpactBudget = -1 // Start with the walk budget exhausted, without racing a timer.
		res := callPreviewWait(t, s, args(20*time.Second))
		payload := resultJSON(t, res)
		require.Equal(t, false, payload["complete"], resultText(res))
		require.Contains(t, payload["incomplete_reasons"], "step analysis deadline reached")
		requireContractNotFresh(t, res)
	})
	t.Run("wait expired", func(t *testing.T) {
		s, pend, _, args := previewWaitFixture(t)
		pend()
		res := callPreviewWait(t, s, args(250*time.Millisecond))
		requireContractNotFresh(t, res)
		payload := resultJSON(t, res)
		require.Equal(t, "pending", payload["graph_freshness"])
		require.Contains(t, payload, "touched_files", "an expired wait must still give the preview")
	})
}

// An expired wait on a pending publication reports the real tier, reason
// and consumer wait duration in the nested freshness proof and in _meta,
// not the selection-time reason and duration.
func TestPreviewEditPendingProofReportsRealTier(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	s, pend, _, args := previewWaitFixture(t)
	pend()
	res := callPreviewWait(t, s, args(250*time.Millisecond))
	require.False(t, res.IsError, resultText(res))
	payload := resultJSON(t, res)
	require.Equal(t, "pending", payload["graph_freshness"], resultText(res))
	require.Equal(t, false, payload["complete"])
	nested, _ := payload["freshness"].(map[string]any)
	require.Equal(t, false, nested["fresh"], "%v", nested)
	require.Equal(t, "pending", nested["graph_freshness"], "%v", nested)
	require.Equal(t, "graph_pending", nested["fresh_reason"], "%v", nested)
	require.GreaterOrEqual(t, nested["waited_ms"], float64(freshnessPollMS), "%v", nested)
	meta := contractFreshness(t, res)
	require.Equal(t, false, meta["fresh"], "%v", meta)
	require.Equal(t, "pending", meta["graph_freshness"], "%v", meta)
	require.Equal(t, "graph_pending", meta["fresh_reason"], "%v", meta)
	require.GreaterOrEqual(t, meta["waited_ms"], int64(freshnessPollMS), "%v", meta)
}

// A failed publication reports the real failed tier, reason and duration
// in the nested proof and _meta.
func TestPreviewEditFailedProofReportsRealTier(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	s, _, _, args := previewWaitFixture(t)
	setPendingFile(s, "repo/target.go", true)
	res := callPreviewWait(t, s, args(250*time.Millisecond))
	require.False(t, res.IsError, resultText(res))
	payload := resultJSON(t, res)
	require.Equal(t, "failed", payload["graph_freshness"], resultText(res))
	require.Equal(t, false, payload["complete"])
	nested, _ := payload["freshness"].(map[string]any)
	require.Equal(t, false, nested["fresh"], "%v", nested)
	require.Equal(t, "failed", nested["graph_freshness"], "%v", nested)
	require.Equal(t, "graph_failed", nested["fresh_reason"], "%v", nested)
	require.Contains(t, nested, "waited_ms", "%v", nested)
	meta := contractFreshness(t, res)
	require.Equal(t, false, meta["fresh"], "%v", meta)
	require.Equal(t, "failed", meta["graph_freshness"], "%v", meta)
	require.Equal(t, "graph_failed", meta["fresh_reason"], "%v", meta)
	require.Contains(t, meta, "waited_ms", "%v", meta)
}
