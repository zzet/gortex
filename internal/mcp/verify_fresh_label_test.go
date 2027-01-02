//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

const freshLabelTarget = "repo/target.go::Target"

// freshLabelCalls are the public reads that wait for their relation scope.
func freshLabelCalls() map[string]struct {
	facade string
	args   map[string]any
} {
	target := map[string]any{"symbol": freshLabelTarget}
	return map[string]struct {
		facade string
		args   map[string]any
	}{
		"change.verify": {"change", map[string]any{"operation": "verify", "source": map[string]any{"changes": []map[string]any{
			{"symbol_id": freshLabelTarget, "new_signature": "func Target(x int)"}}}}},
		"change.edit_plan":  {"change", map[string]any{"operation": "edit_plan", "target": target}},
		"change.impact":     {"change", map[string]any{"operation": "impact", "target": target}},
		"change.guards":     {"change", map[string]any{"operation": "guards", "target": target}},
		"change.tests":      {"change", map[string]any{"operation": "tests", "target": target}},
		"search.symbols":    {"search", map[string]any{"operation": "symbols", "query": "Target"}},
		"relations.callers": {"relations", map[string]any{"operation": "callers", "target": target}},
		"relations.usages":  {"relations", map[string]any{"operation": "usages", "target": target}},
	}
}

func freshLabelArgs(args map[string]any, wait time.Duration) map[string]any {
	out := map[string]any{"require_fresh": true, "freshness_scope": "relations", "output": map[string]any{"format": "json"},
		"wait_deadline": time.Now().Add(wait).Format(time.RFC3339Nano)}
	for name, value := range args {
		out[name] = value
	}
	return out
}

// setPendingTarget reports an edit of the target's file whose relations are
// not published. The returned func ends that state.
func setPendingTarget(s *Server, failed bool) (settle func()) {
	return setPendingFile(s, "repo/target.go", failed)
}

func setPendingFile(s *Server, file string, failed bool) (settle func()) {
	watcher := s.currentWatcher().(*explicitTierWatcher)
	path := s.multiIndexer.ResolveFilePath(file)
	state := indexer.MutationTierState{Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now(), Failed: failed}
	watcher.mu.Lock()
	defer watcher.mu.Unlock()
	watcher.paths = map[string]indexer.MutationTierState{path: state}
	return func() {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		state.RelationsAt = time.Now()
		watcher.paths = map[string]indexer.MutationTierState{path: state}
	}
}

// freshnessPollMS is the shortest wait a call can have: it looks again only
// after a 25 ms tick.
const freshnessPollMS = 25

// onFreshnessWait runs the next of steps each time a call to s is about to
// wait, so nothing is published before the wait has begun.
func onFreshnessWait(s *Server, steps ...func()) {
	s.freshnessWaitHook = func() {
		if len(steps) == 0 {
			return
		}
		step := steps[0]
		steps = steps[1:]
		step()
	}
}

// requireFreshLabels returns the answer's freshness after checking that the
// body and _meta agree.
func requireFreshLabels(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	require.False(t, res.IsError, resultText(res))
	fields, _ := resultJSON(t, res)["freshness"].(map[string]any)
	meta, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
	require.Equal(t, fields["fresh"], meta["fresh"], "body %v, _meta %v", fields, meta)
	return fields
}

func TestGraphReadsReportTheFreshnessTheyWaitedFor(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	for name, call := range freshLabelCalls() {
		t.Run(name, func(t *testing.T) {
			s, _, mutate := explicitFreshnessFixture(t)
			fields := requireFreshLabels(t, callFacadeThroughMiddleware(t, s, t.Context(), call.facade, freshLabelArgs(call.args, 20*time.Second)))
			require.Equal(t, true, fields["fresh"], "%v", fields)
			require.Equal(t, "fresh", fields["graph_freshness"])
			require.NotContains(t, fields, "fresh_reason")

			// The edit the call waits for changes the graph. That must neither
			// leave its old pending state on the answer nor void the proof.
			settle := setPendingTarget(s, false)
			onFreshnessWait(s, func() {
				mutate()
				settle()
			})
			res := callFacadeThroughMiddleware(t, s, t.Context(), call.facade, freshLabelArgs(call.args, 20*time.Second))
			fields = requireFreshLabels(t, res)
			require.Equal(t, true, fields["fresh"], "%v", fields)
			require.Equal(t, "fresh", fields["graph_freshness"])
			require.GreaterOrEqual(t, fields["waited_ms"], float64(freshnessPollMS), "the label must carry the wait")
			require.NotContains(t, resultJSON(t, res), "pending_files")
		})
	}
}

func TestVerifyClaimsNoFreshnessWithoutProof(t *testing.T) {
	changes := `[{"symbol_id":"` + freshLabelTarget + `","new_signature":"func Target(x int)"}]`
	call := func(t *testing.T, s *Server, handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), wait time.Duration) *mcp.CallToolResult {
		t.Helper()
		req := mcp.CallToolRequest{}
		req.Params.Name = "verify_change"
		req.Params.Arguments = map[string]any{"changes": changes, "format": "json", "require_fresh": true, "freshness_scope": "relations",
			"wait_deadline": time.Now().Add(wait).Format(time.RFC3339Nano)}
		res, err := s.wrapToolHandler(handler)(t.Context(), req)
		require.NoError(t, err)
		return res
	}
	t.Run("graph changed during the read", func(t *testing.T) {
		s, _, mutate := explicitFreshnessFixture(t)
		fields := requireFreshLabels(t, call(t, s, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, err := s.handleVerifyChange(ctx, req)
			mutate()
			return res, err
		}, 20*time.Second))
		require.Equal(t, false, fields["fresh"], "%v", fields)
		require.Equal(t, "graph_unknown", fields["fresh_reason"])
	})
	t.Run("no healthy watcher", func(t *testing.T) {
		s, _, _ := explicitFreshnessFixture(t)
		s.currentWatcher().(*explicitTierWatcher).enabled = false
		fields := requireFreshLabels(t, call(t, s, s.handleVerifyChange, 20*time.Second))
		require.Equal(t, false, fields["fresh"], "%v", fields)
		require.Equal(t, "unknown", fields["graph_freshness"])
	})
	for name, failed := range map[string]bool{"deadline_exceeded": false, "graph_failed": true} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := explicitFreshnessFixture(t)
			setPendingTarget(s, failed)
			res := call(t, s, s.handleVerifyChange, 250*time.Millisecond)
			fields := requireFreshLabels(t, res)
			require.Equal(t, false, fields["fresh"], "%v", fields)
			require.Equal(t, name, fields["fresh_reason"])
			payload := resultJSON(t, res)
			require.Equal(t, false, payload["complete"])
			require.Contains(t, payload, "checked_callers", "an expired wait must still give the verdict")
		})
	}
}

// The wait before the handler and the one inside it share one budget.
func TestVerifyWaitsOneBudget(t *testing.T) {
	freshness := requestFreshness{requireFresh: true}
	ctx := withConsumerWaitDeadline(t.Context(), "verify_change", freshness)
	first := freshness.effectiveDeadline(time.Now(), ctx)
	require.Equal(t, first, freshness.effectiveDeadline(time.Now().Add(time.Minute), ctx))
	require.WithinDuration(t, time.Now().Add(freshnessDefaultWait), first, time.Second)

	require.Equal(t, t.Context(), withConsumerWaitDeadline(t.Context(), "get_callers", freshness))
	require.Equal(t, t.Context(), withConsumerWaitDeadline(t.Context(), "verify_change", requestFreshness{}))
}

// A call gives its dispatch slot back only when it has to wait, so that the
// walk of every other call stays under the dispatch cap.
func TestRelationConsumersKeepTheirDispatchSlotUnlessTheyWait(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	calls := map[string]map[string]any{
		"verify":    freshLabelCalls()["change.verify"].args,
		"edit_plan": freshLabelCalls()["change.edit_plan"].args,
		"tests":     freshLabelCalls()["change.tests"].args,
		"contract":  {"operation": "contract", "target": map[string]any{"symbol": freshLabelTarget}},
	}
	var released atomic.Int32
	prev := releaseDispatchSlot
	t.Cleanup(func() { releaseDispatchSlot = prev })
	releaseDispatchSlot = func(ctx context.Context) bool {
		released.Add(1)
		return prev(ctx)
	}
	for name, args := range calls {
		t.Run(name, func(t *testing.T) {
			s, _, _ := explicitFreshnessFixture(t)
			call := func(wait time.Duration) int32 {
				t.Helper()
				released.Store(0)
				res := callFacadeThroughMiddleware(t, s, t.Context(), "change", freshLabelArgs(args, wait))
				require.False(t, res.IsError, resultText(res))
				return released.Load()
			}
			require.Zero(t, call(20*time.Second), "nothing is pending")
			setPendingTarget(s, true)
			require.Zero(t, call(20*time.Second), "a failed edit is not waited for")
			setPendingTarget(s, false)
			require.NotZero(t, call(250*time.Millisecond), "a wait must not hold the slot")
		})
	}
}

func TestVerifyWaitRecordsItsCancellation(t *testing.T) {
	s, viewCtx, _ := explicitFreshnessFixture(t)
	setPendingTarget(s, false)
	ctx, cancel := context.WithCancel(viewCtx)
	onFreshnessWait(s, func() {}, cancel) // cancelled after one poll
	req := mcp.CallToolRequest{}
	req.Params.Name = "verify_change"
	req.Params.Arguments = map[string]any{"changes": `[{"symbol_id":"` + freshLabelTarget + `","new_signature":"func Target()"}]`, "require_fresh": true}
	require.Nil(t, s.awaitWatchedFreshness(ctx, "verify_change", req, takeRequestFreshness(&req)))
	outcome := requestViewFromContext(ctx).freshnessOutcome()
	require.NotNil(t, outcome)
	require.False(t, outcome.fresh)
	require.Equal(t, freshReasonInterrupted, outcome.reason)
	require.GreaterOrEqual(t, outcome.waited, freshnessPollMS*time.Millisecond)
}

// A repo-relative spelling resolves in the wait and in the handler; the
// final proof must answer for that canonical ID, not the raw spelling,
// or it reports unknown for an answer that was waited for and proven.
func TestVerifyRelativeIDProofUsesCanonicalSpelling(t *testing.T) {
	s, _, _ := explicitFreshnessFixture(t)
	root, known := s.multiIndexer.RepoRoot("repo")
	require.True(t, known)
	ctx := WithSessionCWD(t.Context(), root)
	req := mcp.CallToolRequest{}
	req.Params.Name = "verify_change"
	req.Params.Arguments = map[string]any{
		"changes":         `[{"symbol_id":"target.go::Target","new_signature":"func Target(x int)"}]`,
		"format":          "json",
		"require_fresh":   true,
		"freshness_scope": "relations",
		"wait_deadline":   time.Now().Add(20 * time.Second).Format(time.RFC3339Nano),
	}
	res, err := s.wrapToolHandler(s.handleVerifyChange)(ctx, req)
	require.NoError(t, err)
	fields := requireFreshLabels(t, res)
	require.Equal(t, true, fields["fresh"], "%v", fields)
	require.Equal(t, "fresh", fields["graph_freshness"], "%v", fields)
}

// With a degraded watcher the tier evidence is unknown. A TOON verdict
// carries that line in its body, and _meta must carry the same evidence
// instead of the route wait's fresh:true.
func TestVerifyTOONUnknownTierReachesMeta(t *testing.T) {
	s, _, _ := explicitFreshnessFixture(t)
	s.currentWatcher().(*explicitTierWatcher).enabled = false
	req := mcp.CallToolRequest{}
	req.Params.Name = "verify_change"
	req.Params.Arguments = map[string]any{
		"changes":         `[{"symbol_id":"` + freshLabelTarget + `","new_signature":"func Target(x int)"}]`,
		"format":          "toon",
		"require_fresh":   true,
		"freshness_scope": "relations",
		"wait_deadline":   time.Now().Add(20 * time.Second).Format(time.RFC3339Nano),
	}
	res, err := s.wrapToolHandler(s.handleVerifyChange)(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	require.Contains(t, resultText(res), "relations: unknown")
	meta, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
	require.NotNil(t, meta, resultText(res))
	require.Equal(t, false, meta["fresh"], "%v", meta)
	require.Equal(t, "unknown", meta["graph_freshness"], "%v", meta)
}

// The same canonicalization covers edit_plan and tests, whose waits
// resolve the relative spelling before their handlers run.
func TestEditPlanAndTestsRelativeIDProofUsesCanonicalSpelling(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	for name, args := range map[string]map[string]any{
		"edit_plan": {"operation": "edit_plan", "target": map[string]any{"symbol": "target.go::Target"}},
		"tests":     {"operation": "tests", "target": map[string]any{"symbol": "target.go::Target"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := explicitFreshnessFixture(t)
			root, known := s.multiIndexer.RepoRoot("repo")
			require.True(t, known)
			ctx := WithSessionCWD(t.Context(), root)
			res := callFacadeThroughMiddleware(t, s, ctx, "change", freshLabelArgs(args, 20*time.Second))
			fields := requireFreshLabels(t, res)
			require.Equal(t, true, fields["fresh"], "%v", fields)
			require.Equal(t, "fresh", fields["graph_freshness"], "%v", fields)
		})
	}
}
