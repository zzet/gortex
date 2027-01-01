//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// Run the sibling writer between the strict read's two observations. Inside
// the writer, a second observation with no wait budget checks the open window;
// the registered relation handler then has to notice the completed one.
func TestDedicatedFreshRelationsReplacementScope(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	for _, tc := range []struct {
		name                 string
		auto, whole, foreign bool
	}{
		{name: "base ignores sibling file"},
		{name: "base ignores sibling rebuild", whole: true},
		{name: "base covers foreign endpoint", foreign: true},
		{name: "auto covers sibling file", auto: true},
		{name: "auto covers sibling rebuild", auto: true, whole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack, sibling := multiOwnerRelationFixture(t)
			require.NoError(t, stack.leases.RegisterRepositoryOwner(sibling))
			mi := stack.srv.multiIndexer
			const target = "repo/edit.go::Old"
			args := map[string]any{
				"operation": "callers", "target": map[string]any{"symbol": target},
				"options": strictRelationArgs(5 * time.Second), "output": map[string]any{"format": "json"},
			}
			base := ""
			if !tc.auto {
				base = "repo"
				args["view"] = map[string]any{"kind": "base", "graph_id": stack.graphID}
			}
			var observed, blocked bool
			var observeErr, writeErr error
			t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
				if tc.whole {
					if writer != "repository" || !slices.Contains(paths, "sibling") {
						return
					}
				} else if (writer != "structuralBatch" && writer != "indexFile") || !slices.Contains(paths, "sibling/sibling.go") {
					return
				}
				_, pending, err := stack.srv.awaitQuietReplace(t.Context(), time.Now(), nil, base)
				observed, blocked, observeErr = true, pending != nil, err
			}))
			freshReadReplaceProbe = sync.OnceFunc(func() {
				if tc.whole {
					_, writeErr = mi.IndexRepo("sibling")
					return
				}
				if tc.foreign {
					stack.store.AddEdge(&graph.Edge{
						From: "sibling/sibling.go::Sibling", To: target, Kind: graph.EdgeCalls, FilePath: "sibling/sibling.go",
					})
				}
				path := filepath.Join(stack.siblingRoot, "sibling.go")
				writeErr = os.WriteFile(path, []byte("package sibling\nfunc Sibling() {}\nfunc Added() {}\n"), 0o644)
				if writeErr == nil {
					writeErr = mi.GetIndexer("sibling").IndexFile(path)
				}
			})
			t.Cleanup(func() { freshReadReplaceProbe = nil })
			ctx := WithSessionCWD(t.Context(), stack.repoRoot)
			res, err := stack.srv.mcpServer.GetTool("relations").Handler(ctx, makeReq("relations", args))
			require.NoError(t, err)
			require.NoError(t, writeErr)
			require.NoError(t, observeErr)
			require.True(t, observed, resultText(res))
			require.Equal(t, tc.auto || tc.foreign, blocked, "open replacement")
			if tc.auto || tc.foreign {
				require.True(t, res.IsError, resultText(res))
				require.Contains(t, resultText(res), "reindex_in_flight")
				require.NotContains(t, resultText(res), `"callers":`)
				return
			}
			require.False(t, res.IsError, resultText(res))
			freshness := resultFreshness(t, res)
			require.Equal(t, stack.graphID, freshness["graph_id"])
			require.Equal(t, true, freshness["exact"])
			require.Equal(t, true, freshness["fresh"])
		})
	}
}
