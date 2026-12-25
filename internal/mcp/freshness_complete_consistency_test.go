package mcp

import (
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestReconcileFreshnessConsistency_NeverClaimsFreshWhenIncomplete(t *testing.T) {
	t.Run("pending relations applied before route fresh rider", func(t *testing.T) {
		res := mcp.NewToolResultText(`{"total_edges":2,"edges":[{"from":"repo/app/a0/ts/caller.ts::directCall","to":"repo/app/a0/ts/target.ts::run"}]}`)

		pending := make(map[string]any)
		relationFreshness{
			state: "pending",
			scope: "relations",
			files: []string{"repo/app/a0/ts/caller.ts"},
		}.apply(pending)
		res = decorateResultWithFreshness(res, pending)

		// Route wait succeeded (fresh: true), e.g., right after an edit to a file
		// containing both direct calls and import-alias calls.
		res = decorateResultWithFreshness(res, map[string]any{
			"fresh":          true,
			"requested_view": "auto",
			"waited_ms":      78,
		})

		text, ok := singleTextContent(res)
		require.True(t, ok)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &decoded))
		freshness, ok := decoded["freshness"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, false, freshness["complete"])
		require.Equal(t, false, freshness["fresh"])
		require.Equal(t, "graph_pending", freshness["fresh_reason"])
		require.Equal(t, "pending", freshness["graph_freshness"])
	})

	t.Run("route fresh applied before incomplete pending relations", func(t *testing.T) {
		res := mcp.NewToolResultText(`{"total_edges":1}`)
		res = decorateResultWithFreshness(res, map[string]any{
			"fresh":     true,
			"waited_ms": 12,
		})
		res = decorateResultWithFreshness(res, map[string]any{
			"complete":        false,
			"graph_freshness": "pending",
		})

		text, ok := singleTextContent(res)
		require.True(t, ok)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &decoded))
		freshness := decoded["freshness"].(map[string]any)
		require.Equal(t, false, freshness["complete"])
		require.Equal(t, false, freshness["fresh"])
		require.Equal(t, "graph_pending", freshness["fresh_reason"])
	})

	t.Run("complete false without graph_freshness uses incomplete_answer", func(t *testing.T) {
		fields := map[string]any{
			"complete": false,
			"fresh":    true,
		}
		reconcileFreshnessConsistency(fields)
		require.Equal(t, false, fields["fresh"])
		require.Equal(t, "incomplete_answer", fields["fresh_reason"])
	})

	t.Run("complete true preserves fresh true", func(t *testing.T) {
		fields := map[string]any{
			"complete":        true,
			"fresh":           true,
			"graph_freshness": "fresh",
		}
		reconcileFreshnessConsistency(fields)
		require.Equal(t, true, fields["fresh"])
		require.Nil(t, fields["fresh_reason"])
	})

	t.Run("mergeFreshnessResultMeta reconciles combined fields", func(t *testing.T) {
		res := mcp.NewToolResultText("plain text output")
		res = mergeFreshnessResultMeta(res, map[string]any{
			"complete":        false,
			"graph_freshness": "pending",
		})
		res = mergeFreshnessResultMeta(res, map[string]any{
			"fresh": true,
		})
		freshness, ok := res.Meta.AdditionalFields["freshness"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, false, freshness["complete"])
		require.Equal(t, false, freshness["fresh"])
		require.Equal(t, "graph_pending", freshness["fresh_reason"])
	})
}
