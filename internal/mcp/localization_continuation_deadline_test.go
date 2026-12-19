//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/localizationauth"
)

func TestLocalizationContinuationRollsBackWhenChildDeadlineExpires(t *testing.T) {
	t.Setenv("GORTEX_HOOK_SESSION_DIR", t.TempDir())
	server := setupPresetServer(t, ToolPolicyConfig{Preset: FacadeSurfaceVersion, Mode: "defer"})
	server.ToolCallTimeout = time.Second
	token, ok := localizationauth.NewToken()
	require.True(t, ok)

	synctest.Test(t, func(t *testing.T) {
		ctx := WithSessionID(t.Context(), "continuation-child-deadline")
		terminal := server.localizationFor(ctx)
		completion := newLocalizationCompletion(true, "")
		completion.digest = testEvidenceDigest()
		const task = "Change the storage index"
		terminal.armForTask(completion, task)

		childDeadline := make(chan error, 1)
		childResult := make(chan bool, 1)
		server.facades.capture(mcpgo.NewTool("explore", mcpgo.WithString("task", mcpgo.Required())), func(child context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			<-child.Done()
			childDeadline <- child.Err()
			return mcpgo.NewToolResultText("successful leaf after its deadline"), nil
		})
		handler := server.boundToolHandler(func(child context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			result, err := server.handleFacade(child, "explore", req)
			childResult <- err == nil && result != nil && !result.IsError
			return result, err
		})
		req := mcpgo.CallToolRequest{Params: mcpgo.CallToolParams{
			Name: "explore",
			Arguments: map[string]any{
				"operation": "task", "task": task,
				"options":                    map[string]any{"continue_task": true},
				localizationauth.ArgumentKey: token,
			},
		}}
		result, err := handler(ctx, req)
		require.NoError(t, err)
		require.NoError(t, ctx.Err(), "the parent request still has its budget")
		require.NotNil(t, result)
		require.True(t, result.IsError)
		require.Contains(t, resultText(result), "exceeded its 1s deadline")
		require.ErrorIs(t, <-childDeadline, context.DeadlineExceeded)
		require.True(t, <-childResult, "the child produced a successful result after its deadline")
		synctest.Wait()
		requireLocalizationTerminalReplay(t, terminal.block("search", "text", nil), "search", "text")
		_, acknowledged := localizationauth.Consume(token)
		require.False(t, acknowledged, "an expired continuation must leave the managed marker intact")
	})
}

// Model both channels being ready without depending on select's random choice.
// The firewall uses this check when it has already received the finished result.
func TestLocalizationContinuationFinishedResultChecksChildLiveness(t *testing.T) {
	parent := context.WithValue(t.Context(), localizationContinuationAcceptanceKey{}, &localizationContinuationAcceptance{})
	child, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancel()
	completed := make(chan *mcpgo.CallToolResult, 1)
	completed <- mcpgo.NewToolResultText("finished")
	require.NoError(t, parent.Err())
	require.ErrorIs(t, child.Err(), context.DeadlineExceeded)
	require.False(t, (<-completed).IsError)
	require.True(t, localizationContinuationChildExpired(parent, child))
	require.False(t, localizationContinuationChildExpired(t.Context(), child), "ordinary tools keep the existing choice")

	live, cancelLive := context.WithTimeout(parent, time.Minute)
	defer cancelLive()
	require.False(t, localizationContinuationChildExpired(parent, live))

	pendingTimer := localizationPendingDeadline{Context: live, deadline: time.Now().Add(-time.Second)}
	require.NoError(t, pendingTimer.Err())
	require.True(t, localizationContinuationChildExpired(parent, pendingTimer), "the clock can reach the deadline before the timer signal")
}

type localizationPendingDeadline struct {
	context.Context
	deadline time.Time
}

func (c localizationPendingDeadline) Deadline() (time.Time, bool) { return c.deadline, true }
