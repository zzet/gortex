package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// initializeOn sends an MCP initialize frame carrying clientInfo.name on ctx
// and returns the instructions from the reply.
func initializeOn(t *testing.T, srv *Server, ctx context.Context, name string) string {
	t.Helper()
	frame := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":%q,"version":""}}}`, name))
	reply := srv.MCPServer().HandleMessage(ctx, frame)
	require.NotNil(t, reply)
	raw, err := json.Marshal(reply)
	require.NoError(t, err)
	var parsed struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &parsed))
	return parsed.Result.Instructions
}
