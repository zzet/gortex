package mcp

import "github.com/zzet/gortex/internal/graph"

func (s *handlerBudgetStore) GetInEdges(id string) []*graph.Edge {
	s.legacyReads++
	return s.Store.GetInEdges(id)
}

func (s *handlerBudgetStore) GetNode(id string) *graph.Node {
	s.legacyReads++
	return s.Store.GetNode(id)
}

func (s *handlerBudgetStore) GetFileSubGraph(path string) ([]*graph.Node, []*graph.Edge) {
	s.legacyReads++
	return s.Store.(graph.FileSubGraphReader).GetFileSubGraph(path)
}

func (s *handlerBudgetStore) GetFileSubGraphCounts(path string) ([]*graph.Node, int) {
	s.legacyReads++
	return s.Store.(graph.FileSubGraphCountReader).GetFileSubGraphCounts(path)
}
