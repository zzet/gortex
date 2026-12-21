package mcp

import (
	"iter"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type findFilesProjectionStore struct {
	*store_sqlite.Store
	globalReads    int
	edgeReads      int
	projectedRepos []string
	fullReads      int
	summaryReads   int
	locationReads  int
	locationRows   int
}

func (s *findFilesProjectionStore) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		s.globalReads++
		s.Store.NodesByKind(kind)(yield)
	}
}

func (s *findFilesProjectionStore) AllNodes() []*graph.Node {
	s.globalReads++
	return s.Store.AllNodes()
}

func (s *findFilesProjectionStore) AllNodesLight() []*graph.Node {
	s.globalReads++
	return s.Store.AllNodesLight()
}

func (s *findFilesProjectionStore) AllEdges() []*graph.Edge {
	s.edgeReads++
	return s.Store.AllEdges()
}

func (s *findFilesProjectionStore) NodesInScopeSeq(repos, files []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	s.fullReads++
	s.projectedRepos = append(s.projectedRepos, repos...)
	return s.Store.NodesInScopeSeq(repos, files, kinds...)
}

func (s *findFilesProjectionStore) NodesLightByKindsInScopeSeq(repos, files []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	s.summaryReads++
	s.projectedRepos = append(s.projectedRepos, repos...)
	return s.Store.NodesLightByKindsInScopeSeq(repos, files, kinds...)
}

func (s *findFilesProjectionStore) FileLocationsInScopeSeq(repos []string) iter.Seq[*graph.Node] {
	s.locationReads++
	s.projectedRepos = append(s.projectedRepos, repos...)
	return func(yield func(*graph.Node) bool) {
		for node := range s.Store.FileLocationsInScopeSeq(repos) {
			s.locationRows++
			if !yield(node) {
				return
			}
		}
	}
}
