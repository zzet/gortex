//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// change.tests must list a test that is published during its require_fresh
// wait, however that test reaches the target.
func TestTestTargetsWaitForThePendingTest(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	const helper, added = "repo/helper.go::Helper", "repo/target.go::Added"
	for name, tc := range map[string]struct {
		target map[string]any
		calls  string
	}{
		"direct call":              {map[string]any{"symbols": []string{freshLabelTarget}}, freshLabelTarget},
		"call through a helper":    {map[string]any{"symbol": freshLabelTarget}, helper},
		"new function in the file": {map[string]any{"file": "repo/target.go"}, added},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, mutate := explicitFreshnessFixture(t)
			call := func(from, to, file string) {
				for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeTests} {
					if kind == graph.EdgeCalls || to != freshLabelTarget || from != helper {
						s.graph.AddEdge(&graph.Edge{From: from, To: to, Kind: kind, FilePath: file, Line: 2, Confidence: 1, Origin: graph.OriginASTResolved})
					}
				}
			}
			s.graph.AddNode(viewRepoNode(helper, "Helper", graph.KindFunction, "repo/helper.go", 1))
			call(helper, freshLabelTarget, "repo/helper.go")
			testFile := s.multiIndexer.ResolveFilePath("repo/late_test.go")
			require.NoError(t, os.WriteFile(testFile, []byte("package repo\n\nfunc TestLate() { "+tc.calls[strings.LastIndex(tc.calls, ":")+1:]+"() }\n"), 0o644))
			args := map[string]any{"operation": "tests", "target": tc.target}
			require.Zero(t, resultJSON(t, callFacadeThroughMiddleware(t, s, t.Context(), "change", freshLabelArgs(args, 20*time.Second)))["total_files"])

			settle := setPendingFile(s, "repo/late_test.go", false)
			onFreshnessWait(s, func() {
				mutate()
				s.graph.AddNode(viewRepoNode(added, "Added", graph.KindFunction, "repo/target.go", 5))
				late := viewRepoNode("repo/late_test.go::TestLate", "TestLate", graph.KindFunction, "repo/late_test.go", 1)
				late.Meta = map[string]any{"is_test": true}
				s.graph.AddNode(late)
				call(late.ID, tc.calls, "repo/late_test.go")
				settle()
			})
			res := callFacadeThroughMiddleware(t, s, t.Context(), "change", freshLabelArgs(args, 20*time.Second))
			fields := requireFreshLabels(t, res)
			payload := resultJSON(t, res)
			require.Equal(t, float64(1), payload["total_files"], "the test published during the wait is missing: %v", payload)
			require.Equal(t, "repo/late_test.go", payload["test_targets"].([]any)[0].(map[string]any)["file"])
			require.Equal(t, true, fields["fresh"], "%v", fields)
			require.GreaterOrEqual(t, fields["waited_ms"], float64(freshnessPollMS), "the label must carry the wait")
		})
	}
}

// The wait covers the whole graph, but the claim is about the named symbols.
func TestTestTargetsClaimNothingAboutAnUnwatchedRepository(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	s, _, _ := explicitFreshnessFixture(t)
	args := map[string]any{"operation": "tests", "target": map[string]any{"symbol": "elsewhere/x.go::X"}}
	fields := requireFreshLabels(t, callFacadeThroughMiddleware(t, s, t.Context(), "change", freshLabelArgs(args, 20*time.Second)))
	require.Equal(t, false, fields["fresh"], "%v", fields)
}

func TestTestTargetsLabelPendingEdits(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	args := map[string]any{"operation": "tests", "target": map[string]any{"symbol": freshLabelTarget}}
	for name, tc := range map[string]struct {
		failed bool
		state  string
		reason string
	}{
		"expired wait": {false, "pending", "deadline_exceeded"},
		"failed edit":  {true, "failed", "graph_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := explicitFreshnessFixture(t)
			setPendingTarget(s, tc.failed)
			// How much of the budget is left once the wait begins depends on the
			// runner, but the wait must last at least that long.
			var left time.Duration
			deadline := time.Now().Add(250 * time.Millisecond)
			onFreshnessWait(s, func() { left = time.Until(deadline) })
			res := callFacadeThroughMiddleware(t, s, t.Context(), "change", freshLabelArgs(args, 250*time.Millisecond))
			fields := requireFreshLabels(t, res)
			require.Equal(t, false, fields["fresh"], "%v", fields)
			require.Equal(t, tc.reason, fields["fresh_reason"])
			require.Equal(t, tc.state, fields["graph_freshness"])
			if !tc.failed {
				require.GreaterOrEqual(t, fields["waited_ms"], float64(left.Milliseconds()), "the label must carry the wait")
			}
			require.Contains(t, resultJSON(t, res), "coverage_note", "the call must still answer")
		})
	}
	t.Run("not asked to wait", func(t *testing.T) {
		s, _, _ := explicitFreshnessFixture(t)
		plain := map[string]any{"operation": "tests", "target": args["target"], "output": map[string]any{"format": "json"}}
		call := func() map[string]any {
			t.Helper()
			res := callFacadeThroughMiddleware(t, s, t.Context(), "change", plain)
			require.False(t, res.IsError, resultText(res))
			fields, _ := resultJSON(t, res)["freshness"].(map[string]any)
			return fields
		}
		require.NotContains(t, call(), "graph_freshness")
		setPendingTarget(s, false)
		started := time.Now()
		require.Equal(t, "pending", call()["graph_freshness"])
		require.Less(t, time.Since(started), 5*time.Second)
	})
}

// A re-index under way elsewhere must not turn the answer into a refusal.
func TestTestTargetsAnswerDuringAReplace(t *testing.T) {
	freshness := requestFreshness{requireFresh: true}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"ids": freshLabelTarget, "require_fresh": true}
	require.False(t, freshReadReplaceGuarded(t.Context(), "get_test_targets", req, freshness))
	require.True(t, freshReadReplaceGuarded(t.Context(), "check_guards", req, freshness))
}
