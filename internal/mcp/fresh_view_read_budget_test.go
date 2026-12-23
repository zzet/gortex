//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// The private projected-source budget covers the read, not view resolution
// or the freshness wait before it.

// spentBeforeBinding starts f's request budget the way the middleware does,
// then marks that entry-time window as already spent, as a slow view binding
// would. The budget override keeps the restarted window generous, so the
// result does not depend on machine speed.
func spentBeforeBinding(f *cleanLinkedSourceFixture) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "read"
		req.Params.Arguments = map[string]any{"operation": "source", "target": map[string]any{"symbol": "repo/main.go::" + f.symbol}}
		started := context.WithValue(ctx, projectedReadBudgetKey{}, 5*time.Second)
		_, _ = f.srv.withProjectedSourceReadBudget(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			started = ctx
			return nil, nil
		})(started, req)
		return context.WithValue(started, projectedSourceDeadlineKey{}, time.Now().Add(-time.Millisecond))
	}
}

// Given a clean linked root whose indexed bytes match, when the request's
// entry-time budget is spent before its view is bound, then the read still returns
// the source: the budget restarts once the view is bound.
func TestCleanLinkedSourceBudgetStartsAfterViewBinding(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	f.prepare = spentBeforeBinding(f)
	result := f.call(t, f.roots[1], 601)
	require.False(t, result.IsError, resultText(result))
	require.Contains(t, extractTextResult(t, result)["source"], `return "clean"`, "pending instead of source: %s", resultText(result))
	require.Empty(t, f.observed["deferred_files"])
}

// Given a deadline the request inherited that is already shorter than the
// budget, when the budget restarts after view binding, then the inherited
// deadline still wins: the read is pending, as before the restart.
func TestCleanLinkedSourceInheritedDeadlineCapsRestartedBudget(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	f.prepare = func(ctx context.Context) context.Context {
		return context.WithValue(ctx, projectedSourceDeadlineKey{}, time.Now().Add(-time.Millisecond))
	}
	result := f.call(t, f.roots[1], 602)
	require.NotContains(t, resultText(result), `return \"clean\"`)
	body := extractTextResult(t, result)
	require.Equal(t, "pending", body["source_state"])
	require.Equal(t, "external_write", body["source_reason"])
	freshness, _ := body["freshness"].(map[string]any)
	require.Equal(t, "pending", freshness["graph_freshness"], "a pending source answer carries a pending freshness label: %s", resultText(result))
	require.Equal(t, "external_write", freshness["file_reason"])
}

// Given a restartable allowance, when the window restarts after view binding,
// then the request's inherited deadline, an exact-fresh retry's wait deadline
// and the caller's deadline each still cap it, and later restarts share it.
func TestRestartedProjectedSourceBudgetKeepsEveryCap(t *testing.T) {
	now := time.Now()
	soon := now.Add(20 * time.Millisecond)
	for _, tc := range []struct {
		name  string
		setup func(context.Context, *projectedSourceAllowance) (context.Context, context.CancelFunc)
	}{
		{name: "inherited", setup: func(ctx context.Context, a *projectedSourceAllowance) (context.Context, context.CancelFunc) {
			a.inherited = soon
			return ctx, func() {}
		}},
		{name: "fresh_wait", setup: func(ctx context.Context, _ *projectedSourceAllowance) (context.Context, context.CancelFunc) {
			return context.WithValue(ctx, freshSymbolDeadlineKey{}, soon), func() {}
		}},
		{name: "caller", setup: func(ctx context.Context, _ *projectedSourceAllowance) (context.Context, context.CancelFunc) {
			return context.WithDeadline(ctx, soon)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowance := &projectedSourceAllowance{tool: "get_symbol_source", restartAfterBind: true}
			ctx := context.WithValue(t.Context(), projectedReadBudgetKey{}, time.Hour)
			ctx, cancel := tc.setup(ctx, allowance)
			defer cancel()
			// The entry-time window in the context is the allowance's own, never a cap.
			ctx = context.WithValue(ctx, projectedSourceDeadlineKey{}, now.Add(-time.Millisecond))
			ctx = context.WithValue(ctx, projectedSourceAllowanceKey{}, allowance)
			first := projectedReadBudgetAfterFreshness(ctx).Value(projectedSourceDeadlineKey{}).(time.Time)
			require.Equal(t, soon, first)
			again := projectedReadBudgetAfterFreshness(context.WithValue(ctx, projectedReadBudgetKey{}, 2*time.Hour))
			require.Equal(t, first, again.Value(projectedSourceDeadlineKey{}).(time.Time), "a later restart shares the first window")
		})
	}
}
