package indexer

import "github.com/zzet/gortex/internal/graph"

type residualBatchCountingStore struct {
	graph.Store

	findNodesByNameCalls     int
	findNodesByNamesCalls    int
	getFileNodesCalls        int
	getFileNodesByPathsCalls int
	getNodeCalls             int
	getNodesByIDsCalls       int
	getOutEdgesCalls         int
	getOutEdgesByIDsCalls    int
	addNodeCalls             int
	addBatchCalls            int
}

func (s *residualBatchCountingStore) FindNodesByName(name string) []*graph.Node {
	s.findNodesByNameCalls++
	return s.Store.FindNodesByName(name)
}

func (s *residualBatchCountingStore) FindNodesByNames(names []string) map[string][]*graph.Node {
	s.findNodesByNamesCalls++
	return s.Store.FindNodesByNames(names)
}

func (s *residualBatchCountingStore) GetFileNodes(path string) []*graph.Node {
	s.getFileNodesCalls++
	return s.Store.GetFileNodes(path)
}

func (s *residualBatchCountingStore) GetFileNodesByPaths(paths []string) map[string][]*graph.Node {
	s.getFileNodesByPathsCalls++
	return s.Store.GetFileNodesByPaths(paths)
}

func (s *residualBatchCountingStore) GetNode(id string) *graph.Node {
	s.getNodeCalls++
	return s.Store.GetNode(id)
}

func (s *residualBatchCountingStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.getNodesByIDsCalls++
	return s.Store.GetNodesByIDs(ids)
}

func (s *residualBatchCountingStore) GetOutEdges(id string) []*graph.Edge {
	s.getOutEdgesCalls++
	return s.Store.GetOutEdges(id)
}

func (s *residualBatchCountingStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.getOutEdgesByIDsCalls++
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

func (s *residualBatchCountingStore) AddNode(node *graph.Node) {
	s.addNodeCalls++
	s.Store.AddNode(node)
}

func (s *residualBatchCountingStore) AddBatch(nodes []*graph.Node, edges []*graph.Edge) {
	s.addBatchCalls++
	s.Store.AddBatch(nodes, edges)
}
