package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// A source read of a declaration that a pending edit removed is a definite
// absence: a typed symbol_not_found error whose message is the ordinary
// not-found headline for that id and whose data names the removal. It is not
// the success-shaped recoverable guidance that get_symbol returns. data
// carries the plain miss's recovery hints too; the helper returns data so a
// caller can check the "did you mean" candidates.
func requireRemovedSymbolError(t *testing.T, result *mcplib.CallToolResult, id string) map[string]any {
	t.Helper()
	require.True(t, result.IsError, "%s", resultText(result))
	require.Len(t, result.Content, 1)
	text, ok := singleTextContent(result)
	require.True(t, ok)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &body), "%s", text)
	require.Equal(t, string(ErrCodeSymbolNotFound), body["error_code"], "%s", text)
	require.Equal(t, "symbol not found: "+id, body["message"], "%s", text)
	data, ok := body["data"].(map[string]any)
	require.True(t, ok, "%s", text)
	require.Equal(t, id, data["id"], "%s", text)
	require.Equal(t, "removed by pending edit", data["reason"], "%s", text)
	require.Equal(t, []any{"get_file_summary", "search_symbols"}, data["suggested_tools"], "%s", text)
	require.NotContains(t, body, "condition", "%s", text)
	require.NotContains(t, body, "recoverable", "%s", text)
	require.NotContains(t, body, "suggested_tools", "hints live in data; the top level stays the typed-error shape: %s", text)
	return data
}
