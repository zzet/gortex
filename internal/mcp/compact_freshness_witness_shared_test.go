package mcp

import (
	"regexp"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// compactTierLine matches any in-band tier label the shared renderer writes.
var compactTierLine = regexp.MustCompile(`^(file|text|declarations|relations|derived): [a-z_]+ \([0-9]+ files\)$`)

// compactPendingFirstLine is the only label a pending compact answer may lead with.
var compactPendingFirstLine = regexp.MustCompile(`^relations: pending \([1-9][0-9]* files\)$`)

// compactWitnessPayload is the answer's first text content: the payload a
// client reads, without the auxiliary session notes that may follow it.
func compactWitnessPayload(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	require.NotNil(t, res)
	require.NotEmpty(t, res.Content)
	text, ok := res.Content[0].(mcp.TextContent)
	require.True(t, ok, "first content is not text: %#v", res.Content[0])
	return text.Text
}
