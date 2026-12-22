package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// linkedPendingRider reads the freshness rider from a JSON body or, for a
// payload with no home for it, from the envelope.
func linkedPendingRider(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	if text, ok := singleTextContent(res); ok {
		var body map[string]any
		if json.Unmarshal([]byte(text), &body) == nil {
			if rider, _ := body["freshness"].(map[string]any); rider != nil {
				return rider
			}
		}
	}
	if rider := metaFreshness(t, res); rider != nil {
		return rider
	}
	t.Fatalf("the result carries no freshness rider: %+v", res.Content)
	return nil
}

func requireWithdrawnTreeAnswer(t *testing.T, f *realCheckoutMutationFixture, tool string, res *mcplib.CallToolResult) {
	t.Helper()
	rider := linkedPendingRider(t, res)
	require.Equal(t, "worktree:"+f.checkoutID, rider["actual_view"], "%s: %+v", tool, rider)
	require.Equal(t, true, rider["exact"], "%s: %+v", tool, rider)
	require.Empty(t, rider["fallback_reason"], "%s: %+v", tool, rider)
}

func linkedPendingEnv(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_PROJECTION", "1")
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
	selectedProjectionRegistry(t)
}
