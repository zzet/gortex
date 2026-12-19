//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestAnalysisRetryHintWithoutAPriorPass(t *testing.T) {
	var state analysisRunState
	require.Equal(t, analysisRetryUnknown, state.retryHint(),
		"with no completed pass to extrapolate from the hint must be the unknown default")
}

func TestAnalysisRetryHintCountsDownThePass(t *testing.T) {
	var state analysisRunState
	state.lastTook.Store(int64(40 * time.Second))
	state.startedAt.Store(time.Now().Add(-10 * time.Second).UnixNano())

	hint := state.retryHint()
	require.Less(t, hint, 40*time.Second, "the hint must shrink as the pass progresses")
	require.Greater(t, hint, analysisRetryFloor, "30s of a 40s pass remains, well above the floor")
}

func TestAnalysisRetryHintIsClamped(t *testing.T) {
	// A pass that already overran its previous runtime should land soon.
	var overrun analysisRunState
	overrun.lastTook.Store(int64(40 * time.Second))
	overrun.startedAt.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	require.Equal(t, analysisRetryFloor, overrun.retryHint())

	// A pass far longer than any tool budget still yields one actionable
	// wait; the caller simply comes back more than once.
	var long analysisRunState
	long.lastTook.Store(int64(6 * time.Minute))
	require.Equal(t, analysisRetryCeiling, long.retryHint(),
		"a hint must never exceed a plausible tool budget")
}

func TestAnalysisPendingPayloadKeepsResponseShape(t *testing.T) {
	payload := analysisPendingPayload(
		AnalysisAvailability{Running: true, RetryAfter: 25 * time.Second}, "communities")

	// A caller that just iterates the collection must not hit a decode
	// error or a missing key while the pass runs.
	collection, ok := payload["communities"].([]any)
	require.True(t, ok, "the collection key must be present and correctly typed")
	require.Empty(t, collection)

	require.Equal(t, "analysis_pending", payload["status"])
	require.Equal(t, 25, payload["retry_after_seconds"])
	require.Contains(t, payload["message"], "retry this call in ~25s")
	require.NotContains(t, payload["message"], "index_repository",
		"a populated graph must not be told to re-index")
}

func TestAnalysisAvailabilityMessageIsEmptyWhenReady(t *testing.T) {
	require.Empty(t, AnalysisAvailability{Ready: true}.Message())
}

// A pass in flight does not make the installed snapshot stale: readers answer
// from it while it matches the graph, and only a stale one is pending.
func TestEnsureAnalysisAnswersFromCurrentSnapshotDuringPass(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "ledger.go::Post", Name: "Post", FilePath: "ledger.go", Language: "go", Kind: graph.KindFunction})
	for i := range 3 {
		name := fmt.Sprintf("Caller%d", i)
		g.AddNode(&graph.Node{ID: "ledger.go::" + name, Name: name, FilePath: "ledger.go", Language: "go", Kind: graph.KindFunction})
		g.AddEdge(&graph.Edge{From: "ledger.go::" + name, To: "ledger.go::Post", Kind: graph.EdgeCalls})
	}
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	t.Cleanup(srv.DrainBackground)

	// The outline ranking is warmed after the pass installs its snapshot.
	var warmups int
	var duringWarmup AnalysisAvailability
	srv.hotspotsFn = func(reader graph.Reader, communities *analysis.CommunityResult, threshold float64) []analysis.HotspotEntry {
		warmups++
		require.True(t, srv.analysisPassActive.Load())
		duringWarmup = srv.ensureAnalysis()
		return analysis.FindHotspots(reader, communities, threshold)
	}
	srv.RunAnalysis()
	require.Equal(t, 1, warmups)
	require.True(t, duringWarmup.Ready, "the installed snapshot still matches the graph")

	srv.analysisPassActive.Store(true)
	defer srv.analysisPassActive.Store(false)
	require.True(t, srv.ensureAnalysis().Ready, "a pass over an unchanged graph changes nothing")

	g.AddNode(&graph.Node{ID: "ledger.go::Void", Name: "Void", FilePath: "ledger.go", Language: "go", Kind: graph.KindFunction})
	stale := srv.ensureAnalysis()
	require.False(t, stale.Ready)
	require.True(t, stale.Running)
	require.False(t, srv.analysisRun.running.Load(), "the pass in flight is joined, not doubled")
}
