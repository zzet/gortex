package graph

import "context"

func (g *Graph) ReadImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	return readMemoryImpactEdges(ctx, ids, q, g, nil)
}

func (l *OverlayLayer) ReadImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	return readMemoryImpactEdges(ctx, ids, q, nil, l)
}

func (l *deltaLayer) ReadImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	return l.work.ReadImpactEdges(ctx, ids, q)
}

func (dw *DeltaWriter) ReadImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	return dw.view.ReadImpactEdges(ctx, ids, q)
}

// Read directly from the shard or immutable overlay index. GetInEdges and
// GetOutEdges would first copy the entire adjacency of a hub.
func readMemoryImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery, g *Graph, layer *OverlayLayer) (ImpactEdgeBatch, error) {
	ids = uniqueNonEmpty(ids)
	offset := 0
	return q.Collect(ctx, func(_ int, yield func(*Edge) bool) (bool, error) {
		paused := false
		for len(ids) != 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			id := ids[0]
			var edges []*Edge
			var s *shard
			if g != nil {
				s = g.shardFor(id)
				s.mu.RLock()
				if q.Outgoing {
					edges = s.outEdges[id]
				} else {
					edges = s.inEdges[id]
				}
			} else if q.Outgoing {
				edges = layer.OutEdges(id)
			} else {
				edges = layer.InEdges(id)
			}
			for !paused && offset < len(edges) {
				offset++
				paused = !yield(edges[offset-1])
			}
			if s != nil {
				s.mu.RUnlock()
			}
			// An indexed slice proves exact exhaustion without fetching a
			// lookahead row, including when later keys all have empty buckets.
			if offset < len(edges) {
				return true, nil
			}
			ids, offset = ids[1:], 0
		}
		return false, nil
	})
}

// ReadImpactEdges reserves the overlay's observed rows before asking the
// lower reader. Thus a tombstoned base hub cannot spend the entire allowance
// before an overlay-only caller is seen. Merge in ordinary adjacency order:
// input anchors first, surviving lower rows before additions at each anchor.
func (v *OverlaidView) ReadImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	if v.layer == nil {
		return ReadImpactEdges(ctx, v.base, ids, q)
	}
	layer, ok := v.layer.(ImpactEdgeReader)
	if !ok {
		return ImpactEdgeBatch{Truncated: true}, ErrImpactEdgesUnsupported
	}
	own, err := layer.ReadImpactEdges(ctx, ids, q)
	if err != nil || v.base == nil {
		return own, err
	}
	q.ScanLimit -= own.Scanned
	if q.ScanLimit <= 0 {
		own.Truncated = true
		return own, nil
	}
	base, err := ReadImpactEdges(ctx, v.base, ids, q.WithVisibility(v.visibleImpactBaseEdges))
	base.Scanned += own.Scanned
	base.Truncated = base.Truncated || own.Truncated || err != nil
	if len(own.Rows) == 0 {
		return base, err
	}
	if len(base.Rows) == 0 {
		base.Rows = own.Rows
		return base, err
	}
	left := q.Limit
	for _, id := range uniqueNonEmpty(ids) {
		lower, extra := base.Rows[id], own.Rows[id]
		if len(lower)+len(extra) > left {
			base.Truncated = true
			lower = lower[:min(left, len(lower))]
			extra = extra[:left-len(lower)]
		}
		if len(lower)+len(extra) == 0 {
			delete(base.Rows, id)
		} else if len(lower) == 0 {
			base.Rows[id] = extra
		} else {
			base.Rows[id] = append(lower, extra...)
		}
		left -= len(lower) + len(extra)
	}
	return base, err
}

// This is baseEdgeVisible with one checked batch for all claimed endpoints.
// A persisted layer's NodeByID would issue an unchecked query per identity.
func (v *OverlaidView) visibleImpactBaseEdges(ctx context.Context, rows []*Edge) ([]*Edge, error) {
	remaining := rows[:0]
	var owned []string
	for _, e := range rows {
		if v.overlayOwnsBaseEdge(e.From, e.FilePath) || v.overlayClaimsBaseEdge(e) {
			continue
		}
		remaining = append(remaining, e)
		for _, id := range [...]string{e.From, e.To} {
			if v.overlayOwnsIdentity(id) {
				owned = append(owned, id)
			}
		}
	}
	if len(owned) == 0 {
		return remaining, ctx.Err()
	}
	present, err := layerNodeKinds(ctx, v.layer, owned)
	if err != nil {
		return nil, err
	}
	visible := func(id string) bool {
		_, found := present[id]
		return found || !v.overlayOwnsIdentity(id)
	}
	kept := remaining[:0]
	for _, e := range remaining {
		if visible(e.From) && visible(e.To) {
			kept = append(kept, e)
		}
	}
	return kept, ctx.Err()
}
