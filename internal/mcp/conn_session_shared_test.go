package mcp

import (
	"context"
	"encoding/json"
	"testing"
)

// initializeSession runs the MCP initialize handshake through the
// session-aware dispatch path — the same shape the daemon dispatcher
// uses — so mcp-go marks the connected session initialized (the gate
// broadcasts apply before delivering).
func initializeSession(t *testing.T, s *Server, sessionID string) {
	t.Helper()
	ctx := s.WithClientSession(context.Background(), sessionID)
	init := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	if reply := s.MCPServer().HandleMessage(ctx, init); reply == nil {
		t.Fatal("initialize returned no reply")
	}
}
