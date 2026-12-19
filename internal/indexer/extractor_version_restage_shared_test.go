package indexer

import "github.com/zzet/gortex/internal/graph"

// indexStateStore wraps the in-memory graph with a durable-index-state
// capability so the version comparison has a stored row to read.
type indexStateStore struct {
	graph.Store
	st    graph.RepoIndexState
	found bool
}

func (s *indexStateStore) GetRepoIndexState(string) (graph.RepoIndexState, bool, error) {
	return s.st, s.found, nil
}

func (s *indexStateStore) SetRepoIndexState(st graph.RepoIndexState) error {
	s.st, s.found = st, true
	return nil
}
