//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSearchSymbolsSeesActualACKProjectionBeforeAnyReadOrGraphPublication(t *testing.T) {
	previous := pendingFileProjections
	pendingFileProjections = newPendingProjections()
	t.Cleanup(func() { pendingFileProjections = previous })
	server, root := ackModeServer(t, "local")
	expectedLine := searchProjectedAck(t, server, root, "ACKSearchOnly")
	result := callTool(t, server, "search_symbols", map[string]any{"query": "ACKSearchOnly", "query_class": "symbol", "expand": "off", "max_bytes": 0, "limit": 1000})
	require.False(t, result.IsError, "%v", result.Content)
	payload := extractTextResult(t, result)
	rows, _ := payload["results"].([]any)
	found := false
	for _, raw := range rows {
		row := raw.(map[string]any)
		if row["id"] == "main.go::ACKSearchOnly" {
			found = row["file_path"] == "main.go" && row["start_line"] == float64(expectedLine)
		}
	}
	require.True(t, found, "actual acknowledged projection was absent or had wrong file:line: %v", payload)
	require.Nil(t, server.graph.GetNode("main.go::ACKSearchOnly"), "search must not publish a graph mutation")
}

func TestSearchSymbolsNeverBorrowsSiblingPhysicalRootWithSamePrefix(t *testing.T) {
	previous := pendingFileProjections
	pendingFileProjections = newPendingProjections()
	t.Cleanup(func() { pendingFileProjections = previous })
	selected, selectedRoot := ackModeServer(t, "local")
	sibling, siblingRoot := ackModeServer(t, "local")
	searchProjectedAck(t, selected, selectedRoot, "SelectedACK")
	searchProjectedAck(t, sibling, siblingRoot, "SiblingACK")
	result := callTool(t, selected, "search_symbols", map[string]any{"query": "SiblingACK", "query_class": "symbol", "expand": "off", "max_bytes": 0, "limit": 1000})
	require.False(t, result.IsError, "%v", result.Content)
	rows, _ := extractTextResult(t, result)["results"].([]any)
	for _, raw := range rows {
		row := raw.(map[string]any)
		require.NotEqual(t, "main.go::SiblingACK", row["id"], "same graph prefix cannot authorize a different physical checkout's projection")
	}
}
