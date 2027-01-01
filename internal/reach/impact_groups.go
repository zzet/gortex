package reach

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// ImpactGroup is one independently scored seed set. A dependency can occur
// in several groups, at different depths and with different evidence.
type ImpactGroup struct {
	Tiers  [3][]Entry
	Status Status
}

// LookupImpactGroups batches frontiers across files. Store-backed readers
// use the same publication fences as LookupBatchContext. The selected reader
// supplies every row, including when a mask uses a store only for its gates.
// A nil result asks the caller to use ordinary independent lookups when
// coordination or a reader cannot support this fast path.
func LookupImpactGroups(ctx context.Context, reader graph.Reader, groups [][]string) ([]ImpactGroup, map[string]*graph.Node) {
	ids := slices.Concat(groups...)
	if len(ids) == 0 || len(ids) > maxLookupEdges || ctx.Err() != nil {
		return nil, nil
	}
	store, direct := reader.(graph.Store)
	if selected, ok := reader.(interface{ ImpactReachStore() graph.Store }); ok {
		store, direct = selected.ImpactReachStore(), false
	}
	if store == nil {
		// Live views hydrate as they go. Keep that streaming path, so a
		// deadline at depth two cannot erase completed depth-one evidence.
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	scope := seedsScope(ctx, reader, ids)
	release, parked, ok := beginSettledRead(ctx, store, scope, nil)
	if !ok {
		return nil, nil
	}
	if parked {
		release()
		return nil, nil
	}
	unlock, ok := lockResolve(ctx, store)
	if !ok {
		release()
		return nil, nil
	}
	build, mark := generation(scope), markFrontierReads(store)
	nodes, err := graph.GetNodesByIDsContext(ctx, reader, ids)
	var records map[string]cachedRecord
	if err == nil && direct && !mark.pending {
		for _, id := range ids {
			n := nodes[id]
			if n == nil || !ImpactSeedKind(n.Kind) {
				continue
			}
			d1, d2, d3, status, hit := readCached(n, generation(nodeScope(n)))
			if hit {
				if records == nil {
					records = make(map[string]cachedRecord)
				}
				records[id] = cachedRecord{[3][]Entry{d1, d2, d3}, status}
			}
		}
	}
	unlock()
	release()
	if err != nil {
		return nil, nil
	}
	for _, group := range groups {
		// A lone non-indexable seed uses the smaller live-walk limits.
		if len(group) == 1 {
			if n := nodes[group[0]]; n == nil || !ImpactSeedKind(n.Kind) {
				return nil, nil
			}
		}
	}
	parts := walkGroups(ctx, reader, groups, records)
	if build != generation(scope) || mark.crossed(store) || ctx.Err() != nil {
		return nil, nil
	}
	return parts, nodes
}

// Keep each group's physical scan allowance and multi-seed reservations.
// Share complete identical frontiers, then project the union of callers in
// one round per depth. Never speculate with a prefix that needs replay.
func walkGroups(ctx context.Context, reader graph.Reader, groups [][]string, cached map[string]cachedRecord) []ImpactGroup {
	out := make([]ImpactGroup, len(groups))
	walks := make([]impactWalk, len(groups))
	for i, ids := range groups {
		if len(ids) == 0 {
			continue
		}
		walks[i] = newImpactWalk(ids, walkLimits{lookup: true})
		if len(cached) > 0 {
			seeds := walks[i].current
			slices.Sort(seeds)
			var records []cachedRecord
			for _, id := range seeds {
				row, ok := cached[id]
				if !ok {
					break
				}
				records = append(records, row)
			}
			if len(records) == len(seeds) {
				out[i].Tiers, out[i].Status = mergeRecords(seeds, records)
				walks[i] = impactWalk{}
			}
		}
	}
	batches := make([]graph.ImpactEdgeBatch, len(walks))
	var callers []string
	for depth := 1; depth <= 3; depth++ {
		callers = callers[:0]
		for i := range walks {
			w := &walks[i]
			if len(w.current) == 0 || w.status.Truncated {
				continue
			}
			if w.scan <= 0 || ctx.Err() != nil {
				w.status.Truncated = true
				continue
			}
			slices.Sort(w.current)
			// File seeds are disjoint, but transitive callers frequently
			// converge. Compare at most 32 small frontiers without hashing.
			if depth > 1 {
				if shared := sharedFrontier(w, walks[:i], batches[:i]); shared != nil {
					batches[i] = *shared
					continue
				}
			}
			batch, err := w.readFrontier(ctx, reader, depth, true)
			if err != nil {
				w.status.Truncated = true
				continue
			}
			batches[i] = batch
			for _, rows := range batch.Rows {
				for _, edge := range rows {
					callers = append(callers, edge.From)
				}
			}
		}
		if len(callers) == 0 {
			for i := range walks {
				if len(walks[i].current) > 0 && batches[i].Truncated {
					walks[i].status.Truncated = true
				}
			}
			break
		}
		kinds, err := graph.GetNodeKindsByIDsContext(ctx, reader, callers)
		for i := range walks {
			w := &walks[i]
			if len(w.current) == 0 || w.status.Truncated {
				continue
			}
			if err != nil || ctx.Err() != nil {
				w.status.Truncated = true
				continue
			}
			out[i].Tiers[depth-1] = w.advance(ctx, reader, depth, batches[i], kinds)
		}
	}
	for i := range walks {
		if walks[i].visited != nil {
			out[i].Status = walks[i].finish()
		}
	}
	return out
}

func sharedFrontier(w *impactWalk, previous []impactWalk, batches []graph.ImpactEdgeBatch) *graph.ImpactEdgeBatch {
	for i := range previous {
		p, b := &previous[i], &batches[i]
		if !p.status.Truncated && !b.Truncated && b.Scanned < w.scan && slices.Equal(p.current, w.current) {
			return b
		}
	}
	return nil
}
