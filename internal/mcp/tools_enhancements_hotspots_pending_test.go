//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// TestFindHotspots_PendingBeforeFirstAnalysisPass pins the on-demand
// contract for kind=hotspots: before the first RunAnalysis pass lands
// (analysisEpoch == 0, so the cached ranking does not exist), the
// handler must report analysis_pending with a retry hint instead of an
// empty ranking — an empty list is indistinguishable from "the graph
// has no hotspots" and starves the god_nodes rollup too. Regression
// for the silent {"hotspots": [], "total": 0} on fresh daemons.
func TestFindHotspots_PendingBeforeFirstAnalysisPass(t *testing.T) {
	srv, _ := setupTestServer(t)
	seedHotspotNodes(t, srv, 12)
	require.GreaterOrEqual(t, srv.graph.NodeCount(), 10,
		"fixture must clear the handler's minimum-size check")

	srv.analysisMu.RLock()
	stale := srv.analysisSnapshotCurrentLocked()
	srv.analysisMu.RUnlock()
	require.False(t, stale, "a fresh test server must not have a current analysis snapshot")

	req := mcplib.CallToolRequest{}
	req.Params.Name = "analyze"
	req.Params.Arguments = map[string]any{}
	res, err := srv.handleFindHotspots(context.Background(), req)
	require.NoError(t, err)
	if res.IsError {
		tc, _ := res.Content[0].(mcplib.TextContent)
		t.Fatalf("handler errored: %s", tc.Text)
	}

	payload := decodeJSONResult(t, res)
	require.Equal(t, "analysis_pending", payload["status"],
		"hotspots must disclose the on-demand pass, not serve an empty cache silently")
	require.Contains(t, payload, "retry_after_seconds")
	hotspots, ok := payload["hotspots"].([]any)
	require.True(t, ok, "the hotspots collection key must stay present and typed")
	require.Empty(t, hotspots)

	msg, _ := payload["message"].(string)
	require.False(t, strings.Contains(msg, "index_repository"),
		"the graph is populated; only the analysis pass is missing")
	require.Contains(t, msg, "nothing to re-index",
		"a pending analysis must not tell a populated graph to re-index")
}

// seedHotspotNodes tops the graph up with plain function nodes so the
// handler's minimum-size check (>= 10 symbols) passes on the small
// setupTestServer fixture.
func seedHotspotNodes(t *testing.T, srv *Server, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		id := "hotspot_fixture.go::Fn" + strings.Repeat("I", i+1)
		srv.graph.AddNode(&graph.Node{
			ID: id, Kind: graph.KindFunction, Name: "Fn" + strings.Repeat("I", i+1),
			FilePath: "hotspot_fixture.go",
		})
	}
}

// Each consumer must start analysis itself. A call to another tool must not
// be needed to turn a cold result into the published ranking.
func TestHotspotConsumersStartAnalysis(t *testing.T) {
	for _, surface := range []string{"god-nodes", "surprises", "report", "get_architecture", "get_repo_outline", "gortex_wakeup", "explicit"} {
		t.Run(surface, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "ledger.go::Post", Name: "Post", FilePath: "ledger.go", Language: "go", Kind: graph.KindFunction})
			for i := range 15 {
				name := fmt.Sprintf("Caller%d", i)
				caller := "ledger.go::" + name
				g.AddNode(&graph.Node{ID: caller, Name: name, FilePath: "ledger.go", Language: "go", Kind: graph.KindFunction})
				g.AddEdge(&graph.Edge{From: caller, To: "ledger.go::Post", Kind: graph.EdgeCalls})
			}
			srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
			t.Cleanup(srv.DrainBackground)
			read := func() map[string]any {
				switch surface {
				case "god-nodes":
					return readResource(t, srv.handleResourceGodNodes, "gortex://god-nodes")
				case "surprises":
					return readResource(t, srv.handleResourceSurprises, "gortex://surprises")
				case "report":
					return readResource(t, srv.handleResourceReport, "gortex://report")
				}
				handler := srv.handleFindHotspots
				req := mcplib.CallToolRequest{}
				args := map[string]any{"format": "json"}
				switch surface {
				case "get_architecture":
					handler = srv.handleGetArchitecture
				case "get_repo_outline":
					handler = srv.handleGetRepoOutline
				case "gortex_wakeup":
					handler = srv.handleGortexWakeup
				case "explicit":
					args["threshold"] = 0.1
				}
				req.Params.Arguments = args
				result, err := handler(t.Context(), req)
				require.NoError(t, err)
				require.False(t, result.IsError)
				return decodeJSONResult(t, result)
			}
			cold := read()
			require.Equal(t, "analysis_pending", cold["status"])
			require.Positive(t, cold["retry_after_seconds"])
			require.NotEmpty(t, cold["message"])
			switch surface {
			case "god-nodes":
				require.Equal(t, []any{}, cold["god_nodes"])
			case "surprises":
				require.Equal(t, []any{}, cold["cross_community_hubs"])
			case "explicit":
				require.Equal(t, []any{}, cold["hotspots"])
			case "report":
				require.Contains(t, cold["pending_fields"], "hotspots")
				require.EqualValues(t, 16, cold["total_nodes"])
				require.Nil(t, cold["hotspots"])
			case "get_architecture", "get_repo_outline":
				require.Contains(t, cold["pending_fields"], "hotspots")
				require.NotEmpty(t, cold["summary"])
				require.Equal(t, []any{}, cold["hotspots"])
			case "gortex_wakeup":
				require.Contains(t, cold["pending_fields"], "hotspots")
				require.Contains(t, cold["markdown"], "Retry in")
				require.Contains(t, cold["markdown"], "16 indexed symbols")
			}
			// The cold read started the pass. Wait for that pass to finish, not
			// for its snapshot to be installed: the pass keeps running, and
			// ensureAnalysis keeps answering analysis_pending, through its
			// warm-up tail after the install. If no read started a pass, the
			// wait ends at once and the currency check below fails. The bound
			// only limits how long a hung pass takes to fail; a background pass
			// may yield to other tool calls in the process at each checkpoint.
			require.Eventually(t, func() bool { return !srv.analysisRun.running.Load() },
				time.Minute, 10*time.Millisecond, "the pass the cold read started must finish")
			require.True(t, srv.analysisSnapshotStillCurrent(), "the finished pass must leave a current snapshot")
			warm := read()
			require.NotContains(t, warm, "status")
			switch surface {
			case "god-nodes":
				require.NotEmpty(t, warm["god_nodes"])
			case "surprises":
				require.Contains(t, warm, "cross_community_hubs")
			case "report":
				require.Positive(t, warm["hotspots"])
			case "gortex_wakeup":
				require.Contains(t, warm["markdown"], "`Post`")
			case "explicit":
				require.NotEmpty(t, warm["hotspots"])
				req := makeReq("analyze", map[string]any{"threshold": 500.0, "format": "json"})
				result, err := srv.handleFindHotspots(t.Context(), req)
				require.NoError(t, err)
				empty := decodeJSONResult(t, result)
				require.NotContains(t, empty, "status")
				require.EqualValues(t, 0, empty["total"])
			default:
				require.NotEmpty(t, warm["hotspots"])
			}
		})
	}
}
