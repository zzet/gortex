package indexer

import "github.com/zzet/gortex/internal/graph"

// chainOverlayCacheHits sums a stack cache's hits over every per-stack read.
func chainOverlayCacheHits(c *graph.BaseProjectionCache) int {
	total := 0
	for _, stats := range []func() (int, int){
		c.StackFileNodeStats, c.StackNodeStats, c.StackFileStats, c.StackNameStats, c.StackPlacementStats,
		c.StackInIdentityStats, c.StackStats, c.StackRecordedEdgeStats, c.StackLayerAdjacencyStats, c.StackRefFactStats,
	} {
		hits, _ := stats()
		total += hits
	}
	return total
}
