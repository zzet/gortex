package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func decodeRenameErrorResp(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	require.True(t, res.IsError, "%v", res.Content)
	require.NotEmpty(t, res.Content)
	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	return resp
}
