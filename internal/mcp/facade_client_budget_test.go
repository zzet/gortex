//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Antigravity CLI writes a tool result above ~10 KB to a file, so a facade
// reply without a caller budget is fitted to antigravityTextMaxBytes rather
// than the 40 KB default. Other clients and an explicit budget are unchanged.
func TestAntigravityFacadeRepliesFitTheInlineBudget(t *testing.T) {
	srv, dir := setupTestServer(t)
	var src strings.Builder
	src.WriteString("package wide\n\n")
	for i := range 300 {
		fmt.Fprintf(&src, "// Handler%03d handles request kind %03d.\nfunc Handler%03d(input string) string { return input }\n\n", i, i, i)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wide.go"), []byte(src.String()), 0o644))
	_, err := srv.indexer.Index(dir)
	require.NoError(t, err)

	summaryBytes := func(session, client string, output map[string]any) int {
		srv.NoteSessionClient(session, client, "1.0")
		args := map[string]any{"operation": "summary", "target": map[string]any{"file": "wide.go"}}
		if output != nil {
			args["output"] = output
		}
		res := callFacadeThroughMiddleware(t, srv, WithSessionID(t.Context(), session), "read", args)
		require.False(t, res.IsError, "%s: %s", session, extractTextFromContent(t, res.Content))
		return len(extractTextFromContent(t, res.Content))
	}
	require.LessOrEqual(t, summaryBytes("ag", "antigravity-client", nil), antigravityTextMaxBytes)
	require.Greater(t, summaryBytes("cc", "claude-code", nil), antigravityTextMaxBytes)
	require.Greater(t, summaryBytes("ag-all", "antigravity-client", map[string]any{"max_bytes": 0}), antigravityTextMaxBytes)
	require.Greater(t, summaryBytes("ag-20k", "antigravity-client", map[string]any{"max_bytes": 20_000}), antigravityTextMaxBytes)
}
