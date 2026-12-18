package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestLazyImpactMembershipsExcludeInferredOwners(t *testing.T) {
	// Two disjoint call trees have different published communities and
	// processes. The selected view adds a structural and a terminal user.
	store, _ := buildAnalysisCacheTestGraph(t, 0)
	t.Cleanup(func() { _ = store.Close() })
	const direct = "direct.go::Use"
	store.AddBatch([]*graph.Node{
		{ID: direct, Name: "Use", Kind: graph.KindFunction, FilePath: "direct.go", Language: "go"},
		{ID: "entry.go::Entry", Name: "Entry", Kind: graph.KindFunction, FilePath: "entry.go", Language: "go"},
		{ID: parameterImpactOwner, Name: "Handle", Kind: graph.KindFunction, FilePath: "handler.go", Language: "go"},
		{ID: "other.go::Other", Name: "Other", Kind: graph.KindFunction, FilePath: "other.go", Language: "go"},
	}, []*graph.Edge{
		{From: "entry.go::Entry", To: direct, Kind: graph.EdgeCalls, FilePath: "entry.go", Line: 2},
		{From: "other.go::Other", To: parameterImpactOwner, Kind: graph.EdgeCalls, FilePath: "other.go", Line: 2},
	})
	s, metrics := populateAnalysisForTest(store)
	require.NoError(t, metrics.cacheSaveErr)
	communities, processes := s.communities.NodeToComm, s.processes.NodeToProcs
	require.NotEmpty(t, communities[direct])
	require.NotEmpty(t, communities[parameterImpactOwner])
	require.NotEqual(t, communities[direct], communities[parameterImpactOwner])
	require.NotEmpty(t, processes[direct])
	require.NotEmpty(t, processes[parameterImpactOwner])
	require.NotEqual(t, processes[direct], processes[parameterImpactOwner])
	require.True(t, s.releaseTransientAnalysisIfIdle())

	selected := parameterImpactGraph()
	selected.AddNode(store.GetNode(direct))
	selected.AddEdge(&graph.Edge{From: direct, To: parameterImpactType, Kind: graph.EdgeReferences, Confidence: 1})
	ctx := withRequestView(t.Context(), &requestView{reader: selected})
	seeds := []string{parameterImpactType}
	lazy := s.analyzeImpactLazy(ctx, seeds)
	diff, err := s.analyzeDiffImpact(ctx, seeds)
	require.NoError(t, err)
	for _, got := range []*analysis.ImpactResult{lazy, diff} {
		require.Equal(t, 2, got.TotalAffected)
		require.Equal(t, 1, got.InferredCount)
		require.Equal(t, []string{communities[direct]}, got.AffectedCommunities)
		require.ElementsMatch(t, processes[direct], got.AffectedProcesses)
	}
	assertNoMaterializedAnalysis(t, s)
}

func TestNormalAnalysisConsumersDoNotMaterializeWholeGraphMaps(t *testing.T) {
	store, _ := buildAnalysisCacheTestGraph(t, 80)
	defer store.Close()
	server, metrics := populateAnalysisForTest(store)
	if metrics.cacheSaveErr != nil {
		t.Fatalf("analysis generation save: %v", metrics.cacheSaveErr)
	}
	if !server.releaseTransientAnalysisIfIdle() {
		t.Fatal("analysis compatibility views were not released")
	}
	assertNoMaterializedAnalysis(t, server)

	id := "repo::pkg0::HandleRequest0"
	impact := server.analyzeImpactLazy(context.Background(), []string{id})
	if impact == nil {
		t.Fatal("lazy impact returned nil")
	}
	prediction := &prediction{
		changedIDs: []string{id},
		impactIDs:  []string{id},
		nodes:      server.nodesForIDs(context.Background(), []string{id}),
		impact:     impact,
	}
	_ = server.scoreChangeRisk(prediction)
	if _, err := server.riskGatedSymbols(context.Background(), prediction); err != nil {
		t.Fatal(err)
	}
	assertNoMaterializedAnalysis(t, server)

	node := store.GetNode(id)
	rctx := server.buildRerankContext(context.Background(), "HandleRequest")
	rctx.Prepare([]*rerank.Candidate{{Node: node}})
	if receipt := rctx.CentralityTelemetry(); receipt.NodeCount == 0 {
		t.Fatalf("bounded centrality did not run: %+v", receipt)
	}
	assertNoMaterializedAnalysis(t, server)
}

func assertNoMaterializedAnalysis(t *testing.T, server *Server) {
	t.Helper()
	server.analysisMu.RLock()
	defer server.analysisMu.RUnlock()
	if server.communities != nil || server.processes != nil || server.pageRank != nil ||
		server.hits != nil || server.adjacency != nil || server.autoConcepts != nil ||
		server.leidenCache != nil {
		t.Fatalf("normal consumer materialized compatibility analysis: communities=%t processes=%t pagerank=%t hits=%t adjacency=%t concepts=%t leiden=%t",
			server.communities != nil, server.processes != nil, server.pageRank != nil,
			server.hits != nil, server.adjacency != nil, server.autoConcepts != nil,
			server.leidenCache != nil)
	}
}
