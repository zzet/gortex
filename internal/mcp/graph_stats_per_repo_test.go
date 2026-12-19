//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// In multi-repo mode the per_repo dump carries only node/edge totals per repo
// — no by_kind / by_language histogram and no edges⋈nodes join — so the stats
// payload reads from the persisted counters instead of scanning.
func TestGraphStatsPerRepoTotalsOnlyNoHistogram(t *testing.T) {
	srv := setupMultiRepoStatsServer(t)
	payload := srv.buildGraphStatsPayload(context.Background())

	perRepo, ok := payload["per_repo"].(map[string]any)
	require.True(t, ok, "multi-repo payload must carry per_repo")
	require.Contains(t, perRepo, "repo-a")
	require.Contains(t, perRepo, "repo-b")

	for name, raw := range perRepo {
		if name == "_truncated" {
			continue
		}
		entry, ok := raw.(map[string]any)
		require.True(t, ok, "per_repo[%s] must be an object", name)
		require.Contains(t, entry, "total_nodes", "per_repo[%s] must carry totals", name)
		require.Contains(t, entry, "total_edges", "per_repo[%s] must carry totals", name)
		require.NotContains(t, entry, "by_kind", "per_repo[%s] must omit the node histogram", name)
		require.NotContains(t, entry, "by_language", "per_repo[%s] must omit the language histogram", name)
	}
}

// The whole-graph total_nodes equals the sum of the per_repo totals: both are
// sourced from the same per-repo counters, so the dump is internally
// consistent.
func TestGraphStatsTotalNodesEqualsPerRepoSum(t *testing.T) {
	srv := setupMultiRepoStatsServer(t)
	payload := srv.buildGraphStatsPayload(context.Background())

	total, ok := payload["total_nodes"].(int)
	require.True(t, ok, "total_nodes must be an int")
	require.Positive(t, total)

	perRepo := payload["per_repo"].(map[string]any)
	sum := 0
	for name, raw := range perRepo {
		if name == "_truncated" {
			continue
		}
		entry := raw.(map[string]any)
		n, ok := entry["total_nodes"].(int)
		require.True(t, ok, "per_repo[%s].total_nodes must be an int", name)
		sum += n
	}
	assert.Equal(t, total, sum, "total_nodes must equal the sum of per_repo totals")
}
