package mcp

import (
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

// resultText concatenates a tool result's text content.
func resultText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
