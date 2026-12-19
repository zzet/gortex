package mcp

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// bumpFile rewrites a file and pushes its mtime forward so the
// mtime-keyed staleness check always classifies it as changed
// regardless of filesystem timestamp resolution.
func bumpFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))
}

// reindexResult is the structured payload handleReindexRepository
// returns. Only the fields the tests assert on are decoded.
type reindexResult struct {
	Scope          string   `json:"scope"`
	NodeCount      int      `json:"node_count"`
	EdgeCount      int      `json:"edge_count"`
	FileCount      int      `json:"file_count"`
	StaleFileCount int      `json:"stale_file_count"`
	DurationMs     int64    `json:"duration_ms"`
	ReindexedPaths []string `json:"reindexed_paths"`
}

func decodeReindexResult(t *testing.T, res *mcplib.CallToolResult) reindexResult {
	t.Helper()
	require.NotNil(t, res)
	require.False(t, res.IsError, "tool returned an error result: %s", resultText(res))
	var out reindexResult
	require.NoError(t, json.Unmarshal([]byte(resultText(res)), &out))
	return out
}
