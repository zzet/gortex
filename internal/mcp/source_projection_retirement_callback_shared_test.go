package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type projectionRetirementCoreOnlyStore struct{ graph.Store }

// Withhold file metadata to control retirement, not the bounded relation
// reads used to verify a settled receipt.
func (s *projectionRetirementCoreOnlyStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	return graph.ReadImpactEdges(ctx, s.Store, ids, q)
}
