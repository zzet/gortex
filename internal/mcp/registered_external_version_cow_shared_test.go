package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// Workers report protocol errors to their owning test goroutine instead of
// using FailNow inside the registered SDK dispatch.
func externalVersionRegisteredCall(s *Server, ctx context.Context, id int, name string, args map[string]any) (*mcplib.CallToolResult, error) {
	if !s.IsToolEnabledForSession(ctx, name) {
		return nil, fmt.Errorf("disabled registered tool %s", name)
	}
	s.EnsureToolPromotedForSession(ctx, name)
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		return nil, err
	}
	reply := s.MCPServer().HandleMessage(WithAuthorizedToolCall(ctx, name), frame)
	raw, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	var env struct {
		Error  json.RawMessage        `json:"error"`
		Result *mcplib.CallToolResult `json:"result"`
	}
	if err = json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	if len(env.Error) > 0 && string(env.Error) != "null" {
		return nil, fmt.Errorf("registered protocol error: %s", env.Error)
	}
	if env.Result == nil {
		return nil, fmt.Errorf("missing registered result")
	}
	return env.Result, nil
}
