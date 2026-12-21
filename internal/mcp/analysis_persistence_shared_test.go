package mcp

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
)

type countingAnalysisCacheStore struct {
	*store_sqlite.Store
	store         *store_sqlite.Store
	allNodes      atomic.Int64
	allNodesLight atomic.Int64
	allEdgesLight atomic.Int64
}

func newCountingAnalysisCacheStore(store *store_sqlite.Store) *countingAnalysisCacheStore {
	return &countingAnalysisCacheStore{Store: store, store: store}
}

func (s *countingAnalysisCacheStore) AllNodes() []*graph.Node {
	s.allNodes.Add(1)
	return s.store.AllNodes()
}

func (s *countingAnalysisCacheStore) AllNodesLight() []*graph.Node {
	s.allNodesLight.Add(1)
	return s.store.AllNodesLight()
}

func (s *countingAnalysisCacheStore) AllEdgesLight(kinds ...graph.EdgeKind) []*graph.Edge {
	s.allEdgesLight.Add(1)
	return s.store.AllEdgesLight(kinds...)
}

type mutateBeforeAnalysisCommitStore struct {
	*countingAnalysisCacheStore
	once sync.Once
	node *graph.Node
}

func (s *mutateBeforeAnalysisCommitStore) CommitAnalysisSnapshot(revision uint64, install func()) bool {
	s.once.Do(func() { s.store.AddNode(s.node) })
	return s.store.CommitAnalysisSnapshot(revision, install)
}

func buildAnalysisCacheTestGraph(tb testing.TB, nodeCount int) (*store_sqlite.Store, string) {
	tb.Helper()
	path := tb.TempDir() + "/analysis.sqlite"
	store, err := store_sqlite.Open(path)
	if err != nil {
		tb.Fatal(err)
	}
	nodes := make([]*graph.Node, 0, nodeCount)
	edges := make([]*graph.Edge, 0, nodeCount*2)
	for i := 0; i < nodeCount; i++ {
		id := fmt.Sprintf("repo::pkg%d::HandleRequest%d", i/20, i)
		nodes = append(nodes, &graph.Node{
			ID: id, Kind: graph.KindFunction, Name: fmt.Sprintf("HandleRequest%d", i),
			QualName: fmt.Sprintf("pkg%d.HandleRequest%d", i/20, i),
			FilePath: fmt.Sprintf("pkg%d/file%d.go", i/20, i%20), StartLine: i + 1, EndLine: i + 4,
			Language: "go", RepoPrefix: "repo",
		})
		if i > 0 {
			prev := nodes[i-1].ID
			edges = append(edges, &graph.Edge{From: prev, To: id, Kind: graph.EdgeCalls, FilePath: nodes[i-1].FilePath, Line: i + 2})
		}
		if i > 7 {
			edges = append(edges, &graph.Edge{From: nodes[i-7].ID, To: id, Kind: graph.EdgeReferences, FilePath: nodes[i-7].FilePath, Line: i + 1})
		}
	}
	store.AddBatch(nodes, edges)
	return store, path
}

func populateAnalysisForTest(store graph.Store) (*Server, analysisRunMetrics) {
	server := &Server{graph: store, logger: zap.NewNop()}
	server.analysisMu.Lock()
	metrics := server.populateAnalysisLocked()
	server.analysisMu.Unlock()
	return server, metrics
}
