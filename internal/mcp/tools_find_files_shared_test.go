package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type findFilesResult struct {
	Files []struct {
		Path     string `json:"path"`
		Language string `json:"language"`
		ID       string `json:"id"`
	} `json:"files"`
	Count int `json:"count"`
}

func decodeFindFiles(t *testing.T, res *mcplib.CallToolResult) findFilesResult {
	t.Helper()
	require.False(t, res.IsError)
	var out findFilesResult
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
	return out
}
