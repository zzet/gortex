package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// listToolNamesForSession drives a real tools/list through
// MCPServer.HandleMessage for the given session ID — the same path the
// daemon's per-session dispatcher uses — and returns the visible set.
func listToolNamesForSession(t *testing.T, srv *Server, sessionID string) map[string]bool {
	t.Helper()
	ctx := WithSessionID(context.Background(), sessionID)
	listFrame := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	reply := srv.MCPServer().HandleMessage(ctx, listFrame)
	require.NotNil(t, reply)
	out, _ := json.Marshal(reply)
	var parsed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	names := make(map[string]bool, len(parsed.Result.Tools))
	for _, e := range parsed.Result.Tools {
		names[e.Name] = true
	}
	return names
}
