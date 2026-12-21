package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type contractCoreStatsStore struct {
	*store_sqlite.Store
	checked, legacy, repoScans, counterReads int
}

func (s *contractCoreStatsStore) StatsContext(ctx context.Context) (graph.GraphStats, error) {
	s.checked++
	return s.Store.StatsContext(ctx)
}
func (s *contractCoreStatsStore) Stats() graph.GraphStats {
	s.legacy++
	return s.Store.Stats()
}
func (s *contractCoreStatsStore) RepoStats() map[string]graph.GraphStats {
	s.repoScans++
	return s.Store.RepoStats()
}
func (s *contractCoreStatsStore) AllRepoMemoryEstimates() map[string]graph.RepoMemoryEstimate {
	s.counterReads++
	return s.Store.AllRepoMemoryEstimates()
}
