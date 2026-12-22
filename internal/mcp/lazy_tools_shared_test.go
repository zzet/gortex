package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func callToolsSearch(t *testing.T, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = LazyToolsSearchName
	req.Params.Arguments = args
	result, err := srv.handleToolsSearch(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

func decodeStructured(t *testing.T, result *mcplib.CallToolResult) toolsSearchPayload {
	t.Helper()
	raw, ok := result.StructuredContent.(json.RawMessage)
	require.True(t, ok, "tools_search result must carry a json.RawMessage StructuredContent")
	var body toolsSearchPayload
	require.NoError(t, json.Unmarshal(raw, &body))
	return body
}
