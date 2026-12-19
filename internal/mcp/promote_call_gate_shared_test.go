package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// callToolFrame dispatches one tools/call frame through the real MCP server
// entry point the daemon dispatcher uses and returns the marshalled reply.
func callToolFrame(t *testing.T, srv *Server, ctx context.Context, tool string, args map[string]any) string {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	require.NoError(t, err)
	reply := srv.MCPServer().HandleMessage(ctx, json.RawMessage(frame))
	require.NotNil(t, reply)
	out, err := json.Marshal(reply)
	require.NoError(t, err)
	return string(out)
}
