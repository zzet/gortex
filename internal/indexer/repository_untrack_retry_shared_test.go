package indexer

import (
	"context"
	"errors"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

var (
	errInjectedRepositoryPurge  = errors.New("injected repository purge failure")
	errInjectedVectorRefresh    = errors.New("injected vector refresh failure")
	errInjectedAllGenerationRun = errors.New("injected all-generation eviction failure")
	errInjectedConfigFinalize   = errors.New("injected config finalization failure")
)

type retryableRepositoryCleanupStore struct {
	graph.Store

	mu             sync.Mutex
	purgeFailures  int
	vectorFailures int
	purgeCalls     int
	vectorCalls    int
}

func (s *retryableRepositoryCleanupStore) PurgeRepo(prefix string) error {
	s.mu.Lock()
	s.purgeCalls++
	if s.purgeFailures > 0 {
		s.purgeFailures--
		s.mu.Unlock()
		return errInjectedRepositoryPurge
	}
	s.mu.Unlock()
	if purger, ok := s.Store.(interface{ PurgeRepo(string) error }); ok {
		return purger.PurgeRepo(prefix)
	}
	return nil
}

func (s *retryableRepositoryCleanupStore) ReplaceVectorCorpus(
	ctx context.Context, prefix string, dims int, items []graph.VectorCorpusItem,
) (graph.VectorCorpusStats, error) {
	s.mu.Lock()
	s.vectorCalls++
	if s.vectorFailures > 0 {
		s.vectorFailures--
		s.mu.Unlock()
		return graph.VectorCorpusStats{}, errInjectedVectorRefresh
	}
	s.mu.Unlock()
	if installer, ok := s.Store.(graph.AtomicVectorCorpusInstaller); ok {
		return installer.ReplaceVectorCorpus(ctx, prefix, dims, items)
	}
	return graph.VectorCorpusStats{Dims: dims}, nil
}

func (s *retryableRepositoryCleanupStore) VectorCorpusStats(
	ctx context.Context, dims int,
) (graph.VectorCorpusStats, error) {
	if installer, ok := s.Store.(graph.AtomicVectorCorpusInstaller); ok {
		return installer.VectorCorpusStats(ctx, dims)
	}
	return graph.VectorCorpusStats{}, nil
}

func (s *retryableRepositoryCleanupStore) VectorCorpusStatsForRepo(
	ctx context.Context, prefix string, dims int,
) (graph.VectorCorpusStats, error) {
	if installer, ok := s.Store.(graph.AtomicVectorCorpusInstaller); ok {
		return installer.VectorCorpusStatsForRepo(ctx, prefix, dims)
	}
	return graph.VectorCorpusStats{}, nil
}

func (s *retryableRepositoryCleanupStore) calls() (purge, vector int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.purgeCalls, s.vectorCalls
}
