package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// callRegisteredWithView drives one request through a tool's registered
// handler — the production wrapper chain with the real leaf handler, not the
// leaf stub callWithView installs — from a session that names the routed
// worktree.
func (v *viewStack) callRegisteredWithView(t *testing.T, tool string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	registered := v.srv.MCPServer().GetTool(tool)
	if registered == nil {
		t.Fatalf("tool %q is not registered", tool)
	}
	merged := map[string]any{}
	for name, value := range args {
		merged[name] = value
	}
	merged[viewArgName] = map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}

	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = merged
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), v.repoRoot)
	res, err := registered.Handler(ctx, req)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("%s failed: %s", tool, viewResultText(t, res))
	}
	return res
}

// metaFreshness reads the rider off the response envelope, the carrier for a
// payload whose wire format has no structural home for one.
func metaFreshness(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	if res.Meta == nil {
		return nil
	}
	rider, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
	return rider
}
