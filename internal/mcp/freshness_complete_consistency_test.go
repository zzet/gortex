//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// pendingAfterWaitWatcher reports no pending files on the first TierPaths
// check (so the route/relation wait succeeds) and then surfaces the pending
// edit for the rest of the request (so the served answer is incomplete).
type pendingAfterWaitWatcher struct {
	calls atomic.Int32
	paths map[string]indexer.MutationTierState
}

func (w *pendingAfterWaitWatcher) History() []indexer.GraphChangeEvent { return nil }
func (w *pendingAfterWaitWatcher) HistorySince(time.Time) []indexer.GraphChangeEvent {
	return nil
}
func (w *pendingAfterWaitWatcher) OnSymbolChange(indexer.SymbolChangeCallback) {}

func (w *pendingAfterWaitWatcher) TierPaths() map[string]indexer.MutationTierState {
	if w.calls.Add(1) == 1 {
		return nil
	}
	out := make(map[string]indexer.MutationTierState, len(w.paths))
	for k, v := range w.paths {
		out[k] = v
	}
	return out
}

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
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "caller"), 0o755))
		for rel, src := range map[string]string{
			"go.mod":           "module example.com/p\n\ngo 1.22\n",
			"sub/target.go":    "package sub\n\nfunc Target() {}\n\nfunc DirectCaller() {\n\tTarget()\n}\n",
			"caller/caller.go": "package caller\n\nfunc Initial() {}\n",
		} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(src), 0o644))
		}
		checkoutMutationGit(t, dir, "init", "-q")
		checkoutMutationGit(t, dir, "add", ".")
		checkoutMutationGit(t, dir, "commit", "-q", "-m", "base")

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		_, err := idx.Index(dir)
		require.NoError(t, err)
		s := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
		root := idx.RootPath()

		// Find sub/target.go::Target.
		var targetSymbolID string
		for _, n := range g.AllNodes() {
			if n.Name == "Target" && n.Kind == graph.KindFunction {
				targetSymbolID = n.ID
				break
			}
		}
		require.NotEmpty(t, targetSymbolID)

		// Edit caller/caller.go on disk to add a real cross-package import-alias
		// caller without publishing its relations into the graph yet.
		callerPath := writeUnindexed(t, root, filepath.Join("caller", "caller.go"),
			"package caller\n\nimport alias \"example.com/p/sub\"\n\nfunc AliasCaller() {\n\talias.Target()\n}\n")

		// Await succeeds on the first check, then the pending relations state is
		// observed when decorating the served relations answer.
		s.SetWatcher(&pendingAfterWaitWatcher{paths: map[string]indexer.MutationTierState{
			filepath.Clean(callerPath): {Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()},
		}})

		req := mcp.CallToolRequest{}
		req.Params.Name = "get_callers"
		req.Params.Arguments = map[string]any{
			"id":              targetSymbolID,
			"require_fresh":   true,
			"freshness_scope": "relations",
			"wait_deadline":   time.Now().Add(2 * time.Second).Format(time.RFC3339Nano),
			"format":          "json",
		}
		res, err := s.wrapToolHandler(s.handleGetCallers)(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(res))

		text := resultText(res)
		require.Contains(t, text, "DirectCaller", "direct caller must remain present in the pending answer")
		require.NotContains(t, text, "AliasCaller", "unindexed import-alias caller must be absent while pending")

		payload := resultJSON(t, res)
		freshness, ok := payload["freshness"].(map[string]any)
		require.True(t, ok, text)
		require.Equal(t, false, freshness["complete"])
		require.Equal(t, false, freshness["fresh"])
		require.Equal(t, "graph_pending", freshness["fresh_reason"])
		require.Equal(t, "pending", freshness["graph_freshness"])
		require.Equal(t, "relations", freshness["freshness_scope"])

		require.NotNil(t, res.Meta)
		metaFreshness, ok := res.Meta.AdditionalFields["freshness"].(map[string]any)
		require.True(t, ok, "res.Meta.AdditionalFields[freshness] must be present")
		require.Equal(t, false, metaFreshness["complete"])
		require.Equal(t, false, metaFreshness["fresh"])
		require.Equal(t, "graph_pending", metaFreshness["fresh_reason"])
		require.Equal(t, "pending", metaFreshness["graph_freshness"])

		// Verify the import alias genuinely resolves to Target once indexed.
		_, err = idx.Index(dir)
		require.NoError(t, err)
		s.SetWatcher(&watchedTierFixture{})
		resAfter, err := s.wrapToolHandler(s.handleGetCallers)(t.Context(), req)
		require.NoError(t, err)
		require.False(t, resAfter.IsError, resultText(resAfter))
		require.Contains(t, resultText(resAfter), "DirectCaller")
		require.Contains(t, resultText(resAfter), "AliasCaller")
	})
}

// A lower-bound impact (51 distinct callers over the per-tier cap) is an
// incomplete answer over a current graph: graph freshness stays "fresh",
// but the final fresh bool must never be true, in body or _meta, for any
// wire format.
func TestIncompleteImpactIsNeverFreshInAnyFormat(t *testing.T) {
	for _, format := range []string{"json", "gcx", "toon"} {
		t.Run(format, func(t *testing.T) {
			s, _, _ := explicitFreshnessFixture(t)
			for i := range 51 {
				file := fmt.Sprintf("repo/caller%02d.go", i)
				id := fmt.Sprintf("repo/caller%02d.go::Caller%02d", i, i)
				s.graph.AddNode(viewRepoNode(id, fmt.Sprintf("Caller%02d", i), graph.KindFunction, file, 1))
				s.graph.AddEdge(&graph.Edge{From: id, To: "repo/target.go::Target", Kind: graph.EdgeCalls, FilePath: file, Line: 2, Confidence: 1, Origin: graph.OriginASTResolved})
			}
			req := mcp.CallToolRequest{}
			req.Params.Name = "explain_change_impact"
			req.Params.Arguments = map[string]any{
				"ids":             "repo/target.go::Target",
				"format":          format,
				"require_fresh":   true,
				"freshness_scope": "relations",
				"wait_deadline":   time.Now().Add(20 * time.Second).Format(time.RFC3339Nano),
			}
			res, err := s.wrapToolHandler(s.handleEnhancedChangeImpact)(t.Context(), req)
			require.NoError(t, err)
			require.False(t, res.IsError, resultText(res))
			meta, _ := res.Meta.AdditionalFields["freshness"].(map[string]any)
			require.NotNil(t, meta, resultText(res))
			require.Equal(t, false, meta["fresh"], "%s: %v", format, meta)
			if format == "json" {
				payload := resultJSON(t, res)
				require.Equal(t, false, payload["complete"], resultText(res))
				require.Equal(t, true, payload["lower_bound"], resultText(res))
				freshness, _ := payload["freshness"].(map[string]any)
				require.Equal(t, false, freshness["fresh"], "%v", freshness)
				// The relation tier itself is current and stays reported.
				require.Equal(t, "fresh", freshness["graph_freshness"], "%v", freshness)
				require.Equal(t, "incomplete_answer", freshness["fresh_reason"], "%v", freshness)
			}
		})
	}
}
