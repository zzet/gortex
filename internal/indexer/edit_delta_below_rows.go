package indexer

import "github.com/zzet/gortex/internal/graph"

// The view below's rows at a changed path, kept per stack.
//
// Publishing a delta compares each replaced path's rows with the rows the
// view below holds there (graph.DeltaWriter.Payload: the restated count and
// the drop of a covered path that ended as it was). Through a stack of
// generation layers that is one composed read of the path's nodes and of the
// edges recorded at it per delta. The stack is immutable, so the rows at a
// path are the same for every delta over it that edits the path: they are
// kept per stack key (editDeltaBaseCacheKey), like the prior view
// (edit_delta_prior_view.go), and read once.

type editDeltaPathRows struct {
	nodes    []*graph.Node
	recorded []*graph.Edge
	bytes    int64
}

func cachedEditDeltaBelowRows(key, path string) (editDeltaPathRows, bool) {
	if editDeltaBudget.Limit() <= 0 {
		return editDeltaPathRows{}, false
	}
	editDeltaStackReg.mu.Lock()
	defer editDeltaStackReg.mu.Unlock()
	if entry := editDeltaStackReg.byKey[key]; entry != nil && entry.belowRows != nil {
		if rows, ok := entry.belowRows[path]; ok {
			touchStackLRULocked(key)
			return rows, true
		}
	}
	return editDeltaPathRows{}, false
}

// editDeltaBelowRowsSource answers graph.BelowFileRows for a delta over the
// stack key from the kept rows, reading and keeping a path on first use. Over
// a dirty chain (chain set), base is the view below the chain, the rows are
// kept for it, and the chain's layers are composed over them per read: the
// answer is the view below the delta's.
type editDeltaBelowRowsSource struct {
	key     string
	base    graph.Reader
	chain   *graph.DeltaWriter
	noEvict bool
}

var _ graph.BelowFileRows = editDeltaBelowRowsSource{}

func (s editDeltaBelowRowsSource) BelowFileRows(path string) ([]*graph.Node, []*graph.Edge, bool) {
	nodes, recorded, ok := s.keptRows(path)
	if !ok || s.chain == nil {
		return nodes, recorded, ok
	}
	return s.chain.ChainFileNodesAt(path, nodes), s.chain.ChainRecordedEdgesAt([]string{path}, recorded), true
}

// keptRows is base's rows at path, from the kept rows or read and kept.
func (s editDeltaBelowRowsSource) keptRows(path string) ([]*graph.Node, []*graph.Edge, bool) {
	// Phase 1: check cache without creating a shell entry.
	if editDeltaBudget.Limit() > 0 {
		editDeltaStackReg.mu.Lock()
		if entry := editDeltaStackReg.byKey[s.key]; entry != nil && entry.belowRows != nil {
			if rows, ok := entry.belowRows[path]; ok {
				touchStackLRULocked(s.key)
				editDeltaStackReg.mu.Unlock()
				return rows.nodes, rows.recorded, true
			}
		}
		editDeltaStackReg.mu.Unlock()
	}

	// Phase 2: load unlocked.
	recorded, ok := graph.RecordedEdgesOf(s.base)
	if !ok {
		return nil, nil, false
	}
	nodes := s.base.GetFileNodes(path)
	recEdges := recorded.RecordedEdgesAt([]string{path})
	limit := editDeltaBudget.Limit()
	if limit <= 0 {
		return nodes, recEdges, true
	}
	cost := estimateBelowRowsBytes(path, nodes, recEdges)
	rows := editDeltaPathRows{
		nodes:    nodes,
		recorded: recEdges,
		bytes:    cost,
	}
	if !s.noEvict && cost <= limit && !editDeltaBudget.HasHeadroom(cost) && !editDeltaKeyInvalidated(s.key) {
		evictEditDeltaForHeadroom(s.key, s.key, cost, false)
	}

	// Phase 3: reserve under editDeltaStackReg.mu before lazy entry creation.
	var detached []*graph.BaseProjectionCache
	editDeltaStackReg.mu.Lock()
	if editDeltaBudget.Limit() > 0 {
		entry := editDeltaStackReg.byKey[s.key]
		if (!s.noEvict || entry != nil) && !editDeltaKeyInvalidated(s.key) {
			exists := entry != nil && entry.belowRows != nil
			if exists {
				_, exists = entry.belowRows[path]
			}
			if !exists && editDeltaBudget.TryReserve(cost) {
				if entry == nil {
					entry, detached = getOrCreateStackEntryLocked(s.key)
				} else {
					touchStackLRULocked(s.key)
				}
				if entry.belowRows == nil {
					entry.belowRows = make(map[string]editDeltaPathRows)
				}
				entry.belowRows[path] = rows
				entry.belowBytes += cost
			}
		}
	}
	editDeltaStackReg.mu.Unlock()
	for _, b := range detached {
		b.Detach()
	}
	return rows.nodes, rows.recorded, true
}
