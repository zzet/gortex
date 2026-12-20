package mcp

import "testing"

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
