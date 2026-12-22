package mcp

import (
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

// promptText concatenates the text content of a prompt result.
func promptText(res *mcp.GetPromptResult) string {
	var b strings.Builder
	for _, m := range res.Messages {
		if tc, ok := m.Content.(mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
