package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// Exercise registered middleware/facade lowering through the same HandleMessage
// entry as daemon dispatch. This is protocol integration, not a real client run.
func callEditOperationFrame(t *testing.T, s *Server, ctx context.Context, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	s.EnsureToolPromotedForSession(ctx, name)
	ctx = WithAuthorizedToolCall(ctx, name)
	out := callToolFrame(t, s, ctx, name, args)
	var reply struct {
		Error  any                 `json:"error"`
		Result *mcp.CallToolResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &reply))
	require.Nil(t, reply.Error, "%s", out)
	require.NotNil(t, reply.Result, "%s", out)
	return reply.Result
}
