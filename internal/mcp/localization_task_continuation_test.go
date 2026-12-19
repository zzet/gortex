//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalizationAnswerReadyContinuesExplicitChangeOnSameSession(t *testing.T) {
	server := setupPresetServer(t, ToolPolicyConfig{Preset: FacadeSurfaceVersion, Mode: "defer"})
	ctx := WithSessionID(t.Context(), "localization-change-continuation")
	init := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"pi","version":"1.0"}}}`)
	initReply, err := json.Marshal(server.MCPServer().HandleMessage(ctx, init))
	require.NoError(t, err)
	var initialize struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(initReply, &initialize))
	t.Run("initialize-guidance", func(t *testing.T) {
		assert.Contains(t, initialize.Result.Instructions, "location-only")
	})

	const task = "Drop stale candidates when Storage.Load refreshes its index"
	// Feed deterministic leaf results to the real facade and MCP dispatcher.
	// The first two bounded searches corroborate no new declarations.
	create := newLocalizationRecoveryCompletion()
	create.digest = testEvidenceDigest()
	server.localizationFor(ctx).armForTask(create, task)
	searchCalls, exploreCalls := 0, 0
	spec, ok := server.facades.operation("search", "text")
	require.True(t, ok)
	server.facades.capture(mcpgo.NewTool(spec.Legacy), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		searchCalls++
		return mcpgo.NewToolResultText(`{"matches":[]}`), nil
	})
	server.facades.capture(mcpgo.NewTool("explore", mcpgo.WithString("task", mcpgo.Required())), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		exploreCalls++
		require.Equal(t, task, req.GetString("task", ""))
		require.False(t, req.GetBool("localize", false))
		return mcpgo.NewToolResultJSON(map[string]bool{"continuing": true})
	})

	call := func(id int, name string, args map[string]any) map[string]any {
		t.Helper()
		args["output"] = map[string]any{"format": "json"}
		wire, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		})
		require.NoError(t, err)
		reply, err := json.Marshal(server.MCPServer().HandleMessage(ctx, wire))
		require.NoError(t, err)
		var decoded struct {
			Error  any `json:"error"`
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
				Content           []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(reply, &decoded))
		require.Nil(t, decoded.Error, string(reply))
		require.False(t, decoded.Result.IsError, string(reply))
		if decoded.Result.StructuredContent != nil {
			return decoded.Result.StructuredContent
		}
		require.NotEmpty(t, decoded.Result.Content)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(decoded.Result.Content[0].Text), &payload))
		return payload
	}
	search := map[string]any{"operation": "text", "query": "Storage.Load"}
	first := call(2, "search", search)
	firstCompletion, ok := first["completion"].(map[string]any)
	require.True(t, ok, "%v", first)
	require.Equal(t, "needs_recovery", firstCompletion["state"])
	ready := call(3, "search", search)
	completion, ok := ready["completion"].(map[string]any)
	require.True(t, ok, "%v", ready)
	require.Equal(t, "answer_ready", completion["state"])
	assert.Contains(t, completion["instruction"], "options:{continue_task:true}")
	assert.Contains(t, completion["final_response"], "options:{continue_task:true}")
	assert.Contains(t, completion["instruction"], "location-only")
	assert.NotContains(t, completion["instruction"], "Either way, do not call another tool")

	plainTask := map[string]any{"operation": "task", "task": task}
	replayed := call(4, "explore", plainTask)
	require.Equal(t, completion, replayed["completion"], "ordinary navigation must retain the terminal contract")
	require.Zero(t, exploreCalls)

	continued := call(5, "explore", map[string]any{
		"operation": "task", "task": task, "options": map[string]any{"continue_task": true},
	})
	assert.Equal(t, true, continued["continuing"], "explicit same-request continuation must return the task leaf result")
	assert.Equal(t, 1, exploreCalls, "explicit same-request continuation must enter the task leaf exactly once")
	after := call(6, "search", search)
	assert.NotContains(t, after, "completion", "successful continuation releases the old replay")
	assert.Equal(t, 3, searchCalls)
}
