//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestOutlineHotspotWarmupReusesCompleteRankingAcrossRestart(t *testing.T) {
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	store, path := buildAnalysisCacheTestGraph(t, 80)
	t.Cleanup(func() {
		if store != nil {
			require.NoError(t, store.Close())
		}
	})
	const hubID = "repo::pkg0::HandleRequest1"
	hub := store.GetNode(hubID)
	require.NotNil(t, hub)
	var calls []*graph.Edge
	for i := 40; i < 80; i++ {
		calls = append(calls, &graph.Edge{
			Kind: graph.EdgeCalls, From: fmt.Sprintf("repo::pkg%d::HandleRequest%d", i/20, i), To: hub.ID,
		})
	}
	store.AddBatch(nil, calls)

	reopen := func() {
		t.Helper()
		require.NoError(t, store.Close())
		store = nil
		reopened, err := store_sqlite.Open(path)
		require.NoError(t, err)
		store = reopened
	}
	type observation struct {
		generation int64
		ranking    []analysis.HotspotEntry
		reply      []mcp.Content
	}
	run := func(wantCacheHit bool, wantBuilds int) observation {
		t.Helper()
		logs, entries := observer.New(zap.InfoLevel)
		server := &Server{graph: store, logger: zap.New(logs)}
		defer server.DrainBackground()
		builds := 0
		server.hotspotsFn = func(reader graph.Reader, communities *analysis.CommunityResult, threshold float64) []analysis.HotspotEntry {
			builds++
			require.True(t, server.ensureAnalysis().Ready, "the installed snapshot answers during warmup")
			return analysis.FindHotspots(reader, communities, threshold)
		}
		server.RunAnalysis()

		complete := entries.FilterMessage("mcp: analysis pass complete").All()
		require.Len(t, complete, 1)
		fields := complete[0].ContextMap()
		require.Equal(t, wantCacheHit, fields["cache_hit"])
		require.Equal(t, wantBuilds == 0, fields["hotspots_warmup_cache_hit"])
		require.True(t, server.analysisSnapshotStillCurrent())
		ranking := server.outlineHotspots()
		require.NotEmpty(t, ranking)
		require.Equal(t, hub.ID, ranking[0].ID)
		reply, err := server.handleFindHotspots(t.Context(), mcp.CallToolRequest{})
		require.NoError(t, err)
		require.False(t, reply.IsError)
		require.Equal(t, wantBuilds, builds, "a validated retained ranking should avoid scoring at startup and public reads")
		return observation{server.analysisGeneration.GenerationID, ranking, reply.Content}
	}

	cold := run(false, 1)
	reopen()
	warm := run(true, 0)
	require.Equal(t, cold, warm, "the complete published ranking and public reply must match the cold result")

	revision := store.ViewScopedAnalysis().AnalysisMutationRevision()
	require.NoError(t, store.SaveAnalysisHotspots(t.Context(), revision, warm.generation, []byte("damaged optional ranking")))
	reopen()
	require.Equal(t, cold, run(true, 1), "a damaged optional ranking must leave the core cache hit usable")
	reopen()
	require.Equal(t, cold, run(true, 0), "the repaired ranking should be reused")

	nodes, edges := store.NodeCount(), store.EdgeCount()
	edited := *hub
	edited.StartLine += 20
	edited.EndLine += 20
	store.AddNode(&edited)
	require.Equal(t, nodes, store.NodeCount())
	require.Equal(t, edges, store.EdgeCount())
	reopen()

	changed := run(false, 1)
	require.NotEqual(t, warm.generation, changed.generation)
	require.Equal(t, edited.StartLine, changed.ranking[0].Line)
	reopen()
	require.Equal(t, changed, run(true, 0), "the edited ranking should be the one reused after restart")
}

func TestOutlineHotspotCachePreservesCompleteEmptyResults(t *testing.T) {
	for _, entries := range [][]analysis.HotspotEntry{nil, {}} {
		got, ok := decodeOutlineHotspots(encodeOutlineHotspots(entries))
		require.True(t, ok)
		require.Equal(t, entries, got)
	}
	_, ok := decodeOutlineHotspots(nil)
	require.False(t, ok, "missing data is not a complete empty ranking")
	require.Nil(t, encodeOutlineHotspots([]analysis.HotspotEntry{{FilePath: string([]byte{0xff})}}))
}
