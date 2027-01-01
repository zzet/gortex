//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// On the compact facade the strict binder must answer in public operations:
// the retry names the same operation with a qualified symbol and reminds
// the caller to keep its view and freshness controls, stays a recoverable
// non-error, and makes no freshness claim. Direct legacy calls keep their
// legacy guidance (see TestDedicatedFreshDirectLookupReplacement).
func TestDedicatedFreshFacadeGuidanceIsActionable(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack, _ := dedicatedRelationFixture(t)
	ctx := WithSessionCWD(t.Context(), stack.repoRoot)
	require.NoError(t, os.Mkdir(filepath.Join(stack.repoRoot, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, "nested", "duplicate.go"), []byte("package nested\nfunc Old() {}\n"), 0o644))
	call := func(id string) *mcp.CallToolResult {
		t.Helper()
		args := map[string]any{
			"operation": "callers", "target": map[string]any{"symbol": id},
			"options": strictRelationArgs(5 * time.Second), "output": map[string]any{"format": "json"},
		}
		res, err := stack.srv.mcpServer.GetTool("relations").Handler(ctx, makeReq("relations", args))
		require.NoError(t, err)
		return res
	}

	// Assert on the decoded JSON fields: the serialized text escapes quotes
	// and angle brackets, so raw-text comparisons would test the encoder.
	ambiguous := call("Old")
	require.False(t, ambiguous.IsError, resultText(ambiguous))
	body := resultJSON(t, ambiguous)
	require.Equal(t, true, body["ambiguous"])
	require.Equal(t, "relations", body["tool"])
	require.Equal(t, "callers", body["operation"])
	hint, _ := body["hint"].(string)
	require.Contains(t, hint, `relations(operation:"callers", target:{symbol:"<candidate-id>"})`)
	require.Contains(t, hint, "keeping the same view and freshness controls")
	require.NotContains(t, hint, "get_callers")
	candidates, ok := body["candidates"].([]any)
	require.True(t, ok, "candidates missing: %s", resultText(ambiguous))
	candidateIDs := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		candidate, _ := raw.(map[string]any)
		id, _ := candidate["id"].(string)
		candidateIDs = append(candidateIDs, id)
	}
	require.Contains(t, candidateIDs, "repo/nested/duplicate.go::Old")
	require.Contains(t, candidateIDs, "repo/edit.go::Old")
	require.NotContains(t, body, "freshness")
	require.NotContains(t, body, "retry_controls")

	missing := call("Missing")
	require.False(t, missing.IsError, resultText(missing))
	missBody := resultJSON(t, missing)
	require.Equal(t, string(ErrCodeSymbolNotFound), missBody["condition"])
	message, _ := missBody["message"].(string)
	require.Contains(t, message, `relations(operation:"callers", target:{symbol:"<qualified-symbol-id>"})`)
	require.Contains(t, message, "keeping the same view and freshness controls")
	require.NotContains(t, message, "fresh:true")
	suggested, ok := missBody["suggested_tools"].([]any)
	require.True(t, ok && len(suggested) > 0, "missing guidance lost suggested_tools: %s", resultText(missing))
	require.Equal(t, `relations(operation:"callers", target:{symbol:"<qualified-symbol-id>"})`, suggested[0])
	require.Contains(t, suggested, `search(operation:"symbols")`)
	require.Contains(t, suggested, `search(operation:"text")`)
	require.NotContains(t, missBody, "freshness")
}
