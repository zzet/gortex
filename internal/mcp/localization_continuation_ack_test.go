//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/localizationauth"
)

func TestLocalizationContinuationAcknowledgesOnlyCommittedDispatch(t *testing.T) {
	t.Setenv("GORTEX_HOOK_SESSION_DIR", t.TempDir())
	server := setupPresetServer(t, ToolPolicyConfig{Preset: FacadeSurfaceVersion, Mode: "defer"})
	ctx := WithSessionID(t.Context(), "continuation-ack")
	terminal := server.localizationFor(ctx)
	completion := newLocalizationCompletion(true, "")
	completion.digest = testEvidenceDigest()
	terminal.armForTask(completion, "Change the storage index")

	fail := true
	server.facades.capture(mcpgo.NewTool("explore", mcpgo.WithString("task", mcpgo.Required())), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		require.NotContains(t, req.GetArguments(), "continue_task")
		require.NotContains(t, req.GetArguments(), localizationauth.ArgumentKey)
		if fail {
			return mcpgo.NewToolResultError("simulated failed callback"), nil
		}
		return mcpgo.NewToolResultText("task context"), nil
	})
	for _, shouldFail := range []bool{true, false} {
		fail = shouldFail
		token, ok := localizationauth.NewToken()
		require.True(t, ok)
		req := mcpgo.CallToolRequest{Params: mcpgo.CallToolParams{
			Name: "explore",
			Arguments: map[string]any{
				"operation": "task", "task": "Change the storage index",
				"options":                    map[string]any{"continue_task": true},
				localizationauth.ArgumentKey: token,
			},
		}}
		result, err := server.handleFacade(ctx, "explore", req)
		require.NoError(t, err)
		require.Equal(t, shouldFail, result.IsError)
		receipt, acknowledged := localizationauth.Consume(token)
		require.Equal(t, !shouldFail, acknowledged)
		require.Equal(t, !shouldFail, receipt.Continued)
		require.Equal(t, shouldFail, terminal.block("search", "text", nil) != nil)
	}
}

func TestLocalizationContinuationRollsBackOnRegisteredExactRouteWithdrawal(t *testing.T) {
	t.Setenv("GORTEX_HOOK_SESSION_DIR", t.TempDir())
	stack := newViewStack(t)
	server := stack.srv
	ctx := server.WithClientSession(
		WithSessionCWD(WithSessionID(t.Context(), viewTestSession), stack.worktreeRoot), viewTestSession,
	)
	server.NoteSessionToolPolicy(viewTestSession, FacadeSurfaceVersion, "hide")
	init := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"pi","version":"1.0"}}}`)
	require.NotNil(t, server.MCPServer().HandleMessage(ctx, init))
	const task = "Change the storage index"
	completion := newLocalizationCompletion(true, "")
	completion.digest = testEvidenceDigest()
	server.localizationFor(ctx).armForTask(completion, task)
	var leafCalls atomic.Int32
	server.facades.capture(mcpgo.NewTool("explore", mcpgo.WithString("task", mcpgo.Required())), func(ctx context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		view := requestViewFromContext(ctx)
		if view == nil || view.materialized == nil || view.rider == nil || !view.rider.Exact {
			return nil, errors.New("continuation did not select the exact worktree route")
		}
		if leafCalls.Add(1) == 1 {
			if err := stack.store.Catalog().FlipCheckoutRouteSlot(ctx, store_sqlite.FlipCheckoutRouteSlotRequest{
				CheckoutID:         viewTestWorktree,
				Slot:               store_sqlite.RouteSlotDirty,
				GenerationID:       stack.dirty,
				State:              store_sqlite.RouteActive,
				ExpectedRouteEpoch: view.materialized.CheckoutRouteEpoch,
			}); err != nil {
				return nil, err
			}
			if !noteWorktreeRouteDrift(ctx, view, graphview.CapSourceSnapshot) {
				return nil, errors.New("the route moved without withdrawing the leaf exactness")
			}
		}
		return mcpgo.NewToolResultJSON(map[string]bool{"continuing": true})
	})
	call := func(id int, name string, args map[string]any) string {
		t.Helper()
		wire, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		})
		require.NoError(t, err)
		reply, err := json.Marshal(server.MCPServer().HandleMessage(ctx, wire))
		require.NoError(t, err)
		return string(reply)
	}
	continueRequest := func(id int, token string) string {
		return call(id, "explore", map[string]any{
			"operation": "task", "task": task,
			"options":                    map[string]any{"continue_task": true},
			"view":                       map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree},
			"require_exact":              true,
			localizationauth.ArgumentKey: token,
		})
	}

	refusedNonce, ok := localizationauth.NewToken()
	require.True(t, ok)
	refused := continueRequest(2, refusedNonce)
	require.Contains(t, refused, `"isError":true`)
	require.Contains(t, refused, routeMovedFallbackReason)
	require.EqualValues(t, 1, leafCalls.Load(), "the refusal came after a real leaf")
	_, acknowledged := localizationauth.Consume(refusedNonce)
	require.False(t, acknowledged, "an outer refusal must not retire a host marker")
	replay := call(3, "search", map[string]any{"operation": "text", "query": "storage"})
	require.Contains(t, replay, `"state":"answer_ready"`, "outer refusal must retain the old terminal result")

	acceptedNonce, ok := localizationauth.NewToken()
	require.True(t, ok)
	accepted := continueRequest(4, acceptedNonce)
	var decoded struct {
		Error  any `json:"error"`
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Content           []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(accepted), &decoded))
	require.Nil(t, decoded.Error, accepted)
	require.False(t, decoded.Result.IsError, accepted)
	payload := decoded.Result.StructuredContent
	if len(payload) == 0 || string(payload) == "null" {
		require.NotEmpty(t, decoded.Result.Content, accepted)
		payload = json.RawMessage(decoded.Result.Content[0].Text)
	}
	var body struct {
		Continuing bool `json:"continuing"`
	}
	require.NoError(t, json.Unmarshal(payload, &body))
	require.True(t, body.Continuing, accepted)
	require.EqualValues(t, 2, leafCalls.Load())
	receipt, acknowledged := localizationauth.Consume(acceptedNonce)
	require.True(t, acknowledged)
	require.True(t, receipt.Continued)
}
