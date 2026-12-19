package mcp

import (
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// textOfResult extracts the first text content of a tool result.
func textOfResult(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	for _, c := range res.Content {
		if tc, ok := c.(mcplib.TextContent); ok {
			return tc.Text
		}
	}
	t.Fatal("tool result has no text content")
	return ""
}
