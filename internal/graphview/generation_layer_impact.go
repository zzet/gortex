package graphview

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

// ReadImpactEdges consults only this layer's generation, without treating
// context-path payload as an addition or dropping its physical scan cost.
func (l *GenerationLayer) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if err := l.checkContractInputRevision(ctx); err != nil {
		return graph.ImpactEdgeBatch{Truncated: true}, err
	}
	if len(l.contextPaths) != 0 {
		q = q.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
			return l.serveEdges(rows), ctx.Err()
		})
	}
	batch, err := l.handle.ReadImpactEdges(ctx, ids, q)
	if err != nil {
		return batch, err
	}
	if err := l.checkContractInputRevision(ctx); err != nil {
		return graph.ImpactEdgeBatch{Scanned: batch.Scanned, Truncated: true}, err
	}
	return batch, nil
}
