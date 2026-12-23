//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestFreshCallersProjectionWindowStartsAfterWaitAndIsNotRenewed(t *testing.T) {
	s, _, _ := canonicalPromotionReadFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request := makeReq("get_callers", sharedReceiptCallersArguments())
	var first, second time.Time
	_, err := s.withProjectedSourceReadBudget(func(call context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		allowance := call.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
		require.True(t, allowance.afterFreshness)
		require.True(t, allowance.deadline.IsZero())
		require.Nil(t, call.Value(projectedSourceDeadlineKey{}), "no projection ceiling before the freshness barrier")
		originalWait := call.Value(freshSymbolDeadlineKey{}).(time.Time)
		started := time.Now()
		selected := projectedReadBudgetAfterFreshness(call)
		finished := time.Now()
		first = selected.Value(projectedSourceDeadlineKey{}).(time.Time)
		require.False(t, first.Before(started))
		require.False(t, first.After(finished.Add(projectedReadBudget)))
		require.False(t, first.After(originalWait))
		// Nothing inside the attempt renews its window: neither a later
		// inherited ceiling nor another barrier.
		rebound := context.WithValue(call, projectedSourceDeadlineKey{}, originalWait)
		second = projectedReadBudgetAfterFreshness(rebound).Value(projectedSourceDeadlineKey{}).(time.Time)
		require.Equal(t, first, second)
		require.Equal(t, originalWait, rebound.Value(freshSymbolDeadlineKey{}))
		return mcplib.NewToolResultText("observed"), nil
	})(ctx, request)
	require.NoError(t, err)
}

// A superseded read starts over until the caller's own wait ends. Every attempt
// waits under the caller's unchanged deadline and only then starts a projection
// window of its own.
func TestFreshCallersStartOverUntilTheirWaitEnds(t *testing.T) {
	for _, answered := range []bool{true, false} {
		t.Run(fmt.Sprintf("answered=%t", answered), func(t *testing.T) {
			s, _, _ := canonicalPromotionReadFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			callerDeadline, _ := ctx.Deadline()
			ctx = context.WithValue(ctx, projectedReadBudgetKey{}, 5*time.Millisecond)
			args := sharedReceiptCallersArguments()
			if !answered {
				args[waitDeadlineArgName] = time.Now().Add(500 * time.Millisecond).Format(time.RFC3339Nano)
			}
			calls := 0
			var ceiling, window time.Time
			leaf := func(call context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				calls++
				bound, _ := call.Deadline()
				require.Equal(t, callerDeadline, bound)
				require.Nil(t, call.Value(projectedSourceDeadlineKey{}), "no projection ceiling before the freshness barrier")
				wait := call.Value(freshSymbolDeadlineKey{}).(time.Time)
				next := projectedReadBudgetAfterFreshness(call).Value(projectedSourceDeadlineKey{}).(time.Time)
				if calls == 1 {
					ceiling = wait
				}
				require.Equal(t, ceiling, wait)
				require.False(t, next.After(ceiling))
				require.True(t, next.After(window) || next.Equal(ceiling))
				window = next
				if answered && calls == 5 {
					return mcplib.NewToolResultText("answered"), nil
				}
				return nil, errProjectedSourceMoved
			}
			result, err := s.withProjectedSourceReadBudget(s.retryProjectedSymbolSource(leaf))(ctx, makeReq("get_callers", args))
			require.NoError(t, err)
			require.NoError(t, ctx.Err())
			if answered {
				require.Equal(t, 5, calls)
				require.Equal(t, "answered", resultText(result))
				return
			}
			require.False(t, time.Now().Before(ceiling), "the refusal must not come before the caller's wait is over")
			requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
		})
	}
}

func TestFreshCallersProjectionWindowHonorsExpiredInheritedBoundAndCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		if canceled {
			cancel()
		}
		original := time.Now().Add(-time.Millisecond)
		allowance := &projectedSourceAllowance{tool: "get_callers", afterFreshness: true}
		ctx = context.WithValue(ctx, projectedSourceAllowanceKey{}, allowance)
		ctx = context.WithValue(ctx, projectedSourceDeadlineKey{}, original)
		selected := projectedReadBudgetAfterFreshness(ctx)
		require.Equal(t, original, selected.Value(projectedSourceDeadlineKey{}))
		require.False(t, retryAfterCheckedProjectionChange(selected))
		cancel()
	}
}

func TestFreshCallersWatchedWaitSurvivesZeroWaitReboundWithoutAssemblyTime(t *testing.T) {
	allowance := &projectedSourceAllowance{tool: "get_callers", afterFreshness: true}
	ctx := context.WithValue(t.Context(), projectedSourceAllowanceKey{}, allowance)
	// These are the two observed barrier durations, not invented RPC elapsed
	// time. A zero-wait first call or rebound must remain exactly zero.
	require.Zero(t, recordProjectedWatchedWait(ctx, 0))
	first := recordProjectedWatchedWait(ctx, 25*time.Millisecond)
	require.Equal(t, 25*time.Millisecond, first)
	// Starting or reattaching an assembly budget must add no watched time.
	selected := projectedReadBudgetAfterFreshness(ctx)
	require.Equal(t, first, recordProjectedWatchedWait(selected, 0))
	rebound := projectedReadBudgetAfterFreshness(ctx)
	require.Equal(t, first, recordProjectedWatchedWait(rebound, 0))
	require.Equal(t, 28*time.Millisecond, recordProjectedWatchedWait(rebound, 3*time.Millisecond))
	// A different request and the ordinary controller cannot inherit this sum.
	other := context.WithValue(t.Context(), projectedSourceAllowanceKey{}, &projectedSourceAllowance{tool: "get_callers", afterFreshness: true})
	require.Zero(t, recordProjectedWatchedWait(other, 0))
	require.Equal(t, 2*time.Millisecond, recordProjectedWatchedWait(t.Context(), 2*time.Millisecond))
}
