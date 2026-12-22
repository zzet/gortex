package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// searchSymbolsResp runs search_symbols and decodes the JSON response.
func searchSymbolsResp(t *testing.T, srv *Server, query string) map[string]any {
	t.Helper()
	res := callTool(t, srv, "search_symbols", map[string]any{"query": query})
	require.Falsef(t, res.IsError, "search %q errored", query)
	text := res.Content[0].(mcplib.TextContent).Text
	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &resp))
	return resp
}

func resultIDs(resp map[string]any) []string {
	raw, _ := resp["results"].([]any)
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				out = append(out, id)
			}
		}
	}
	return out
}
