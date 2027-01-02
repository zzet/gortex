package search

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

// SearchViewGenerationsForTest exposes searchViewGenerations to the external
// ranker tests.
func SearchViewGenerationsForTest(ctx context.Context, batcher contextViewGenerationSymbolSearcher, query string, repoAllow []string, viewGens []int64, limit int) (map[int64][]graph.SymbolHit, error) {
	return searchViewGenerations(ctx, batcher, query, repoAllow, viewGens, limit, nil)
}

// SearchViewGenerationsExactFirstForTest is SearchViewGenerationsForTest with
// the early stop after the exact-name tier.
func SearchViewGenerationsExactFirstForTest(ctx context.Context, batcher contextViewGenerationSymbolSearcher, query string, viewGens []int64, limit int, exactSettles func(map[int64][]graph.SymbolHit) bool) (map[int64][]graph.SymbolHit, error) {
	return searchViewGenerations(ctx, batcher, query, nil, viewGens, limit, exactSettles)
}

// ResetFTSRankersForTest drops the per-core rankers.
func ResetFTSRankersForTest() {
	ftsRankers.Range(func(k, _ any) bool { ftsRankers.Delete(k); return true })
}

// SetFTSViewMatchSelectiveHitsForTest sets the selective mode's bound until
// restore runs.
func SetFTSViewMatchSelectiveHitsForTest(n int64) (restore func()) {
	previous := ftsViewMatchSelectiveHits
	ftsViewMatchSelectiveHits = n
	return func() { ftsViewMatchSelectiveHits = previous }
}
