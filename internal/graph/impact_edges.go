package graph

import (
	"context"
	"errors"
)

// ImpactEdgeQuery has two independent, batch-wide limits. Limit counts visible
// candidates; ScanLimit counts physical rows, including rejected and proof rows.
// Origin, confidence and label are always present. WithMeta additionally asks
// for the edge metadata used by selected-reader masks.
type ImpactEdgeQuery struct {
	Outgoing  bool
	Accept    func(EdgeKind) bool
	Limit     int
	ScanLimit int
	WithMeta  bool

	visible func(context.Context, []*Edge) ([]*Edge, error)
}

// WithVisibility composes a reader's mask inside those of its callers. Each
// mask may compact the borrowed batch in place, preserving relative order.
func (q ImpactEdgeQuery) WithVisibility(keep func(context.Context, []*Edge) ([]*Edge, error)) ImpactEdgeQuery {
	if outer := q.visible; outer != nil {
		q.visible = func(ctx context.Context, rows []*Edge) ([]*Edge, error) {
			rows, err := keep(ctx, rows)
			if err != nil || len(rows) == 0 {
				return rows, err
			}
			return outer(ctx, rows)
		}
	} else {
		q.visible = keep
	}
	return q
}

// ImpactEdgeBatch retains the observed prefix even on overflow. Truncated
// means the reader could not prove that the prefix is the complete answer.
type ImpactEdgeBatch struct {
	Rows      map[string][]*Edge
	Scanned   int
	Truncated bool
}

// ImpactEdgeReader is an optional selected-reader capability. Physical readers
// use q.Collect; wrappers must preserve q's masks, order and physical budget.
type ImpactEdgeReader interface {
	ReadImpactEdges(context.Context, []string, ImpactEdgeQuery) (ImpactEdgeBatch, error)
}

var ErrImpactEdgesUnsupported = errors.New("bounded impact adjacency unavailable")

// ReadImpactEdges never unwraps a reader or substitutes unchecked adjacency.
func ReadImpactEdges(ctx context.Context, r Reader, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	if err := ctx.Err(); err != nil {
		return ImpactEdgeBatch{Truncated: true}, err
	}
	if len(ids) == 0 {
		return ImpactEdgeBatch{}, nil
	}
	if q.Limit < 1 || q.ScanLimit < 1 {
		return ImpactEdgeBatch{Truncated: true}, nil
	}
	if reader, ok := r.(ImpactEdgeReader); ok {
		return reader.ReadImpactEdges(ctx, ids, q)
	}
	return readLegacyImpactEdges(ctx, r, ids, q)
}

// Collect drives a resumable physical cursor. read must stop at the first false
// yield, release its locks/SQL cursor before returning, and report whether it
// may have more rows. This lets visibility checks issue batched point queries
// on the same store, even with a one-connection pool.
func (q ImpactEdgeQuery) Collect(ctx context.Context, read func(remaining int, yield func(*Edge) bool) (more bool, err error)) (ImpactEdgeBatch, error) {
	var batch ImpactEdgeBatch
	admitted := 0
	admit := func(edge *Edge) {
		if admitted == q.Limit {
			batch.Truncated = true
			return
		}
		id := edge.To
		if q.Outgoing {
			id = edge.From
		}
		if batch.Rows == nil {
			batch.Rows = make(map[string][]*Edge)
		}
		batch.Rows[id] = append(batch.Rows[id], edge)
		admitted++
	}
	// Stop at the first possible proof row. If masks hide candidates, refill
	// from the cursor in batches, not one statement per hidden endpoint.
	var pending []*Edge
	window := q.Limit
	yield := func(edge *Edge) bool {
		batch.Scanned++
		if ctx.Err() != nil {
			return false
		}
		if edge != nil && (q.Accept == nil || q.Accept(edge.Kind)) {
			if q.visible == nil {
				admit(edge)
			} else {
				pending = append(pending, edge)
			}
		}
		return !batch.Truncated && batch.Scanned < q.ScanLimit && len(pending) <= window && ctx.Err() == nil
	}
	for {
		if err := ctx.Err(); err != nil {
			batch.Truncated = true
			return batch, err
		}
		if q.Limit < 1 || batch.Scanned >= q.ScanLimit {
			batch.Truncated = true
			return batch, nil
		}
		more, err := read(q.ScanLimit-batch.Scanned, yield)
		if len(pending) != 0 && ctx.Err() == nil {
			visible, maskErr := q.visible(ctx, pending)
			if maskErr != nil {
				batch.Truncated = true
				return batch, maskErr
			}
			for _, edge := range visible {
				admit(edge)
				if batch.Truncated {
					break
				}
			}
			pending = pending[:0]
			const refillSize = 128
			window = max(refillSize-1, q.Limit-admitted)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			batch.Truncated = true
			return batch, err
		}
		if batch.Truncated || !more {
			return batch, nil
		}
	}
}

// Older checked projections return only one raw prefix, possibly with an
// internally consumed overflow row. Reserve that row and never widen the read.
func readLegacyImpactEdges(ctx context.Context, r Reader, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	var read func(context.Context, []string, int) (map[string][]*Edge, bool, error)
	if q.Outgoing {
		if reader, ok := r.(interface {
			GetOutEdgesByNodeIDsContext(context.Context, []string, int) (map[string][]*Edge, bool, error)
		}); ok && !q.WithMeta {
			read = reader.GetOutEdgesByNodeIDsContext
		} else if reader, ok := r.(OutgoingMetadataReader); ok {
			read = reader.GetOutEdgesByNodeIDsWithMetadataContext
		}
	} else {
		if reader, ok := r.(interface {
			GetInEdgesByNodeIDsContext(context.Context, []string, int) (map[string][]*Edge, bool, error)
		}); ok && !q.WithMeta {
			read = reader.GetInEdgesByNodeIDsContext
		} else if reader, ok := r.(interface {
			GetInEdgesByNodeIDsWithMetaContext(context.Context, []string, int) (map[string][]*Edge, bool, error)
		}); ok {
			read = reader.GetInEdgesByNodeIDsWithMetaContext
		}
	}
	if read == nil {
		return ImpactEdgeBatch{Truncated: true}, ErrImpactEdgesUnsupported
	}
	limit := min(q.Limit, q.ScanLimit-1)
	if limit <= 0 {
		return ImpactEdgeBatch{Truncated: true}, nil
	}
	ids = uniqueNonEmpty(ids)
	rows, truncated, err := read(ctx, ids, limit)
	batch, scanErr := q.Collect(ctx, func(_ int, yield func(*Edge) bool) (bool, error) {
		for _, id := range ids {
			for _, edge := range rows[id] {
				if !yield(edge) {
					return false, nil
				}
			}
		}
		return false, nil
	})
	// All rows from the legacy call have already crossed the boundary,
	// including on cancellation during classification of its raw prefix.
	batch.Scanned = 0
	for _, edges := range rows {
		batch.Scanned += len(edges)
	}
	if truncated && err == nil {
		batch.Scanned++
	}
	batch.Truncated = batch.Truncated || truncated || err != nil
	if err != nil {
		return batch, err
	}
	return batch, scanErr
}
