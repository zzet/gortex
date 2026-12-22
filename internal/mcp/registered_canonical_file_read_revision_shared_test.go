package mcp

import (
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func requireCanonicalFileReadPartial(t *testing.T, tool string, result *mcplib.CallToolResult) {
	t.Helper()
	if tool == "get_file_summary" {
		requireCanonicalSummaryPartial(t, result)
		return
	}
	requireCanonicalEditingContextPartial(t, result)
}

func requireCanonicalEditingContextPartial(t *testing.T, result *mcplib.CallToolResult) {
	t.Helper()
	require.False(t, result.IsError, "unchanged, independently checked canonical file should return partial data: %s", resultText(result))
	fields := extractTextResult(t, result)
	require.NotEmpty(t, fields["file"])
	require.Contains(t, resultText(result), "main.go::Target")
	require.Contains(t, resultText(result), "main.go::Neighbor")
	require.Empty(t, fields["imports"])
	require.Empty(t, fields["calls"])
	require.Empty(t, fields["called_by"])
	fresh, ok := fields["freshness"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "pending", fresh["graph_freshness"])
	require.Equal(t, "store_busy", fresh["reason"])
	require.Equal(t, false, fresh["complete"])
	require.NotEqual(t, true, fresh["readback_exact"])
}

// requireCanonicalSummaryPartial accepts only the definitions proven from the
// canonical bytes. The rejected SQL rows supply no edges or dependents.
func requireCanonicalSummaryPartial(t *testing.T, result *mcplib.CallToolResult) {
	t.Helper()
	require.False(t, result.IsError, "unchanged, independently checked canonical file should return partial data: %s", resultText(result))
	fields := extractTextResult(t, result)
	require.Contains(t, resultText(result), "main.go::Target")
	require.Contains(t, resultText(result), "main.go::Neighbor")
	require.Empty(t, fields["edges"])
	require.EqualValues(t, 0, fields["total_edges"])
	require.Empty(t, fields["dependents"])
	fresh, ok := fields["freshness"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "pending", fresh["graph_freshness"])
	require.Equal(t, "store_busy", fresh["reason"])
	require.Equal(t, false, fresh["complete"])
	require.NotEqual(t, true, fresh["readback_exact"])
}
