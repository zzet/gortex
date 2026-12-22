package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

func callAnalyze(t *testing.T, srv *Server, kind string, extra map[string]any) map[string]any {
	t.Helper()
	args := map[string]any{"kind": kind}
	for k, v := range extra {
		args[k] = v
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "analyze"
	req.Params.Arguments = args
	res, err := srv.handleAnalyze(context.Background(), req)
	if err != nil {
		t.Fatalf("handleAnalyze(%s): %v", kind, err)
	}
	if res.IsError {
		t.Fatalf("analyze(%s) returned error: %+v", kind, res.Content)
	}
	textBlock := res.Content[0].(mcplib.TextContent)
	var out map[string]any
	if err := json.Unmarshal([]byte(textBlock.Text), &out); err != nil {
		t.Fatalf("analyze(%s) json: %v\n%s", kind, err, textBlock.Text)
	}
	return out
}
