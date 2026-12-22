package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// facadeFrameCaller drives real MCP frames against the registered tool
// surface, so every layer between the wire and the legacy handler runs —
// including the legacy-facade compatibility wrapper that decides whether a
// call is lowered through the public dispatcher. Handler-level helpers such
// as findAndCallHandler bypass that wrapper and cannot see this class of bug.
func facadeFrameCaller(t *testing.T, srv *Server, ctx context.Context) func(int, string, map[string]any) *mcpgo.CallToolResult {
	t.Helper()
	initFrame := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"integration-harness","version":"1.0"}}}`)
	require.NotNil(t, srv.MCPServer().HandleMessage(ctx, initFrame))
	return func(id int, name string, arguments map[string]any) *mcpgo.CallToolResult {
		t.Helper()
		frame, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": arguments},
		})
		require.NoError(t, err)
		reply := srv.MCPServer().HandleMessage(ctx, frame)
		require.NotNil(t, reply)
		raw, err := json.Marshal(reply)
		require.NoError(t, err)
		var envelope struct {
			Error  any                   `json:"error"`
			Result *mcpgo.CallToolResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(raw, &envelope))
		require.Nil(t, envelope.Error)
		require.NotNil(t, envelope.Result)
		return envelope.Result
	}
}
