package indexer

import (
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

type incrementalBatchCountingStore struct {
	graph.Store

	getFileNodes         atomic.Int64
	getFileNodesByPaths  atomic.Int64
	getNode              atomic.Int64
	getNodesByIDs        atomic.Int64
	getInEdges           atomic.Int64
	getInEdgesByNodeIDs  atomic.Int64
	getOutEdges          atomic.Int64
	getOutEdgesByNodeIDs atomic.Int64
	addNode              atomic.Int64
	addEdge              atomic.Int64
	addBatch             atomic.Int64
	reindexEdge          atomic.Int64
	reindexEdges         atomic.Int64
	evictFile            atomic.Int64
	evictFiles           atomic.Int64
	removeEdge           atomic.Int64
}

func (s *incrementalBatchCountingStore) GetFileNodes(path string) []*graph.Node {
	s.getFileNodes.Add(1)
	return s.Store.GetFileNodes(path)
}

func (s *incrementalBatchCountingStore) GetFileNodesByPaths(paths []string) map[string][]*graph.Node {
	s.getFileNodesByPaths.Add(1)
	return s.Store.GetFileNodesByPaths(paths)
}

func (s *incrementalBatchCountingStore) GetNode(id string) *graph.Node {
	s.getNode.Add(1)
	return s.Store.GetNode(id)
}

func (s *incrementalBatchCountingStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.getNodesByIDs.Add(1)
	return s.Store.GetNodesByIDs(ids)
}

func (s *incrementalBatchCountingStore) GetInEdges(id string) []*graph.Edge {
	s.getInEdges.Add(1)
	return s.Store.GetInEdges(id)
}

func (s *incrementalBatchCountingStore) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.getInEdgesByNodeIDs.Add(1)
	return s.Store.GetInEdgesByNodeIDs(ids)
}

func (s *incrementalBatchCountingStore) GetOutEdges(id string) []*graph.Edge {
	s.getOutEdges.Add(1)
	return s.Store.GetOutEdges(id)
}

func (s *incrementalBatchCountingStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.getOutEdgesByNodeIDs.Add(1)
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

func (s *incrementalBatchCountingStore) AddNode(node *graph.Node) {
	s.addNode.Add(1)
	s.Store.AddNode(node)
}

func (s *incrementalBatchCountingStore) AddEdge(edge *graph.Edge) {
	s.addEdge.Add(1)
	s.Store.AddEdge(edge)
}

func (s *incrementalBatchCountingStore) AddBatch(nodes []*graph.Node, edges []*graph.Edge) {
	s.addBatch.Add(1)
	s.Store.AddBatch(nodes, edges)
}

func (s *incrementalBatchCountingStore) ReindexEdge(edge *graph.Edge, oldTo string) {
	s.reindexEdge.Add(1)
	s.Store.ReindexEdge(edge, oldTo)
}

func (s *incrementalBatchCountingStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.reindexEdges.Add(1)
	s.Store.ReindexEdges(batch)
}

func (s *incrementalBatchCountingStore) RemoveEdge(from, to string, kind graph.EdgeKind) bool {
	s.removeEdge.Add(1)
	return s.Store.RemoveEdge(from, to, kind)
}

func (s *incrementalBatchCountingStore) EvictFile(path string) (int, int) {
	s.evictFile.Add(1)
	return s.Store.EvictFile(path)
}

func (s *incrementalBatchCountingStore) EvictFiles(paths []string) (int, int) {
	s.evictFiles.Add(1)
	if batch, ok := s.Store.(graph.FileBatchEvicter); ok {
		return batch.EvictFiles(paths)
	}
	nodes, edges := 0, 0
	for _, path := range paths {
		n, e := s.Store.EvictFile(path)
		nodes += n
		edges += e
	}
	return nodes, edges
}

type incrementalBatchCounts struct {
	batchReads  int64
	pointReads  int64
	batchWrites int64
	pointWrites int64
	evictFiles  int64
	evictFile   int64
}

func (s *incrementalBatchCountingStore) resetCounts() {
	for _, counter := range []*atomic.Int64{
		&s.getFileNodes, &s.getFileNodesByPaths, &s.getNode, &s.getNodesByIDs,
		&s.getInEdges, &s.getInEdgesByNodeIDs, &s.getOutEdges, &s.getOutEdgesByNodeIDs,
		&s.addNode, &s.addEdge, &s.addBatch, &s.reindexEdge, &s.reindexEdges,
		&s.evictFile, &s.evictFiles, &s.removeEdge,
	} {
		counter.Store(0)
	}
}

func (s *incrementalBatchCountingStore) counts() incrementalBatchCounts {
	return incrementalBatchCounts{
		batchReads: s.getFileNodesByPaths.Load() + s.getNodesByIDs.Load() +
			s.getInEdgesByNodeIDs.Load() + s.getOutEdgesByNodeIDs.Load(),
		pointReads: s.getFileNodes.Load() + s.getNode.Load() +
			s.getInEdges.Load() + s.getOutEdges.Load(),
		batchWrites: s.addBatch.Load() + s.reindexEdges.Load() + s.evictFiles.Load(),
		pointWrites: s.addNode.Load() + s.addEdge.Load() + s.reindexEdge.Load() +
			s.evictFile.Load() + s.removeEdge.Load(),
		evictFiles: s.evictFiles.Load(),
		evictFile:  s.evictFile.Load(),
	}
}

var _ graph.FileBatchEvicter = (*incrementalBatchCountingStore)(nil)
