//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

func contractFreshness(t *testing.T, res *mcp.CallToolResult) (meta map[string]any) {
	t.Helper()
	require.False(t, res.IsError, resultText(res))
	meta, _ = res.Meta.AdditionalFields["freshness"].(map[string]any)
	return meta
}

func requireContractFresh(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	meta := contractFreshness(t, res)
	require.Equal(t, true, meta["fresh"], "%v", meta)
	require.Equal(t, "fresh", meta["graph_freshness"])
	require.NotContains(t, meta, "fresh_reason")
	return meta
}

func requireContractNotFresh(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	meta := contractFreshness(t, res)
	require.Equal(t, false, meta["fresh"], "%v", meta)
	require.NotEqual(t, "fresh", meta["graph_freshness"], "%v", meta)
	body, _ := resultJSON(t, res)["freshness"].(map[string]any)
	require.Equal(t, false, body["fresh"], "%v", body)
}

func TestChangeContractReportsTheFreshnessItWaitedFor(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	for name, source := range map[string]func(s *Server) map[string]any{
		"symbols": func(*Server) map[string]any {
			return map[string]any{"source": "symbols", "symbols": contractWaitTarget}
		},
		"ranges": func(*Server) map[string]any {
			return map[string]any{"source": "ranges", "ranges": []any{map[string]any{"file": "repo/target.go", "start_line": 1, "end_line": 1}}}
		},
		"edit": func(s *Server) map[string]any {
			return map[string]any{"source": "edit", "workspace_edit": buildSingleFileEdit(
				s.multiIndexer.ResolveFilePath("repo/target.go"), "package repo\n\nfunc Renamed() {}\n")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, pend, publish := contractWaitFixture(t)
			require.NoError(t, os.WriteFile(s.multiIndexer.ResolveFilePath("repo/target.go"), []byte("func Target() {}\n"), 0o644))
			call := func(format string) *mcp.CallToolResult {
				args := contractWaitArgs(source(s), 20*time.Second)
				args["output"] = map[string]any{"format": format}
				return callFacadeThroughMiddleware(t, s, t.Context(), "change", args)
			}
			res := call("json")
			requireContractFresh(t, res)
			require.Equal(t, true, resultJSON(t, res)["freshness"].(map[string]any)["fresh"], "the body disagrees with _meta")
			res = call("toon")
			requireContractFresh(t, res)
			require.Contains(t, resultText(res), "relations: fresh (0 files)")

			pend()
			published := make(chan struct{})
			go func() {
				defer close(published)
				time.Sleep(200 * time.Millisecond)
				publish()
			}()
			res = call("json")
			<-published
			meta := requireContractFresh(t, res)
			// The clock above starts before the call, which must lower the
			// change before it waits: on a busy runner that takes most of the
			// 200 ms, so only a wait that happened is certain. The late caller
			// in the blast radius shows the answer read the published graph.
			require.Greater(t, meta["waited_ms"], int64(0), "the label must carry the wait")
			require.Equal(t, float64(1), resultJSON(t, res)["blast"].(map[string]any)["total_affected"])
		})
	}
}

func TestChangeContractClaimsNoFreshnessWithoutProof(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	symbols := func(ids string) map[string]any { return map[string]any{"source": "symbols", "symbols": ids} }
	diff := map[string]any{"source": "diff"}
	call := func(t *testing.T, s *Server, source map[string]any) *mcp.CallToolResult {
		t.Helper()
		return callFacadeThroughMiddleware(t, s, t.Context(), "change", contractWaitArgs(source, 20*time.Second))
	}
	t.Run("not asked for", func(t *testing.T) {
		s, _, _ := contractWaitFixture(t)
		args := contractWaitArgs(symbols(contractWaitTarget), 0)
		delete(args, "require_fresh")
		delete(args, "wait_deadline")
		require.NotContains(t, contractFreshness(t, callFacadeThroughMiddleware(t, s, t.Context(), "change", args)), "graph_freshness")
	})
	t.Run("no healthy watcher", func(t *testing.T) {
		s, _, _ := contractWaitFixture(t)
		s.currentWatcher().(*explicitTierWatcher).enabled = false
		requireContractNotFresh(t, call(t, s, symbols(contractWaitTarget)))
	})
	t.Run("a named symbol is not in the graph", func(t *testing.T) {
		s, _, _ := contractWaitFixture(t)
		requireContractNotFresh(t, call(t, s, symbols(contractWaitTarget+",repo/target.go::Missing")))
	})
	t.Run("graph changed during the read", func(t *testing.T) {
		s, _, publish := contractWaitFixture(t)
		stubContractDiff(t, func(int) { publish() })
		requireContractNotFresh(t, call(t, s, diff))
	})
	t.Run("graph changed during the second read", func(t *testing.T) {
		s, pend, publish := contractWaitFixture(t)
		pend()
		reads := stubContractDiff(t, func(int) { publish() })
		requireContractNotFresh(t, call(t, s, diff))
		require.Equal(t, 2, *reads)
	})
	t.Run("caller walk cut short", func(t *testing.T) {
		s, _, _ := contractWaitFixture(t)
		stubContractDiff(t, func(int) {})
		stubDetectImpact(t, func(context.Context, graph.Reader, []string, *analysis.CommunityResult, *analysis.ProcessResult) *analysis.ImpactResult {
			return &analysis.ImpactResult{Risk: analysis.RiskLow, ByDepth: map[int][]analysis.ImpactEntry{}, LowerBound: true, Truncated: true}
		})
		requireContractNotFresh(t, call(t, s, diff))
	})
	t.Run("wait expired", func(t *testing.T) {
		s, pend, _ := contractWaitFixture(t)
		pend()
		requireContractNotFresh(t, callFacadeThroughMiddleware(t, s, t.Context(), "change", contractWaitArgs(symbols(contractWaitTarget), 250*time.Millisecond)))
	})
}
