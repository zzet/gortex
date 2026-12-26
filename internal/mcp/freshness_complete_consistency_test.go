package mcp

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func TestAnIncompleteAnswerIsNeverFresh(t *testing.T) {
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

	t.Run("real get_callers handler with pending import-alias edit never reports fresh true", func(t *testing.T) {
		s, root := newRelationFixture(t)
		callerPath := writeUnindexed(t, root, "caller.go", "package p\n\nimport alias \"example.com/p\"\n\nfunc Caller() {\n\tTarget()\n}\n\nfunc AliasCaller() {\n\talias.Target()\n}\n")
		s.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{
			filepath.Clean(callerPath): {Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()},
		}})

		t.Run("scope_file returns incomplete answer with fresh false", func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Name = "get_callers"
			req.Params.Arguments = map[string]any{
				"id":              targetID(t, s),
				"require_fresh":   true,
				"freshness_scope": "file",
				"wait_deadline":   time.Now().Add(40 * time.Millisecond).Format(time.RFC3339Nano),
				"format":          "json",
			}
			res, err := s.wrapToolHandler(s.handleGetCallers)(t.Context(), req)
			require.NoError(t, err)
			require.False(t, res.IsError, resultText(res))

			payload := resultJSON(t, res)
			freshness, ok := payload["freshness"].(map[string]any)
			require.True(t, ok, resultText(res))
			require.Equal(t, false, freshness["complete"])
			require.Equal(t, false, freshness["fresh"])
			require.Equal(t, "graph_pending", freshness["fresh_reason"])
			require.Equal(t, "pending", freshness["graph_freshness"])
			require.NotContains(t, resultText(res), "AliasCaller")
		})

		t.Run("scope_relations refuses rather than claiming fresh true", func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Name = "get_callers"
			req.Params.Arguments = map[string]any{
				"id":              targetID(t, s),
				"require_fresh":   true,
				"freshness_scope": "relations",
				"wait_deadline":   time.Now().Add(40 * time.Millisecond).Format(time.RFC3339Nano),
				"format":          "json",
			}
			res, err := s.wrapToolHandler(s.handleGetCallers)(t.Context(), req)
			require.NoError(t, err)
			require.True(t, res.IsError, resultText(res))
			require.Contains(t, resultText(res), "pending")
			if res.Meta != nil {
				if freshness, ok := res.Meta.AdditionalFields["freshness"].(map[string]any); ok {
					require.NotEqual(t, true, freshness["fresh"])
				}
			}
		})
	})
}
