package indexer

import (
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// The resolver's provides index (DI `provides_for` bindings) is built from
// every EdgeProvides row of the graph, bucketed by the repository of its
// source node. Through a delta that is a composed scan of the kind over the
// whole store — every tracked repository — plus a placement read of every
// source: seconds per save on a large store, and the same answer on every
// delta over the same stack.
//
// The stack's rows are therefore kept per immutable stack, and each delta
// replaces only the rows sourced in its own change set with the ones its view
// holds for those files. That is the whole difference a delta can make to the
// index: the delta re-derives its changed files, and a row it restates for
// another source (a claimed source whose target moved) keeps the reference's
// name and its provides_for binding, which are all the index reads.

type providesRow struct {
	edge *graph.Edge
	repo string
	file string // the source node's file
}

func cachedEditDeltaProvides(key string) ([]providesRow, bool) {
	if editDeltaBudget.Limit() <= 0 {
		return nil, false
	}
	editDeltaStackReg.mu.Lock()
	defer editDeltaStackReg.mu.Unlock()
	if entry := editDeltaStackReg.byKey[key]; entry != nil && entry.hasProvides {
		touchStackLRULocked(key)
		return entry.provides, true
	}
	return nil, false
}

func storeEditDeltaProvides(key string, rows []providesRow) {
	storeEditDeltaProvidesWithEvict(key, rows, true)
}

func storeEditDeltaProvidesWithEvict(key string, rows []providesRow, allowEvict bool) {
	newBytes := estimateProvidesRowsBytes(key, rows)
	limit := editDeltaBudget.Limit()
	if limit <= 0 {
		return
	}
	if newBytes > limit {
		if !allowEvict {
			return
		}
		editDeltaStackReg.mu.Lock()
		var oldBytes int64
		if entry := editDeltaStackReg.byKey[key]; entry != nil && entry.hasProvides {
			oldBytes = entry.providesBytes
			entry.provides = nil
			entry.hasProvides = false
			entry.providesBytes = 0
			if entry.isEmpty() {
				delete(editDeltaStackReg.byKey, key)
				removeStackKeyFromLRULocked(key)
			}
		}
		editDeltaStackReg.mu.Unlock()
		if oldBytes > 0 {
			editDeltaBudget.Release(oldBytes)
		}
		return
	}
	if !editDeltaBudget.HasHeadroom(newBytes) {
		editDeltaStackReg.mu.Lock()
		if editDeltaBudget.Limit() <= 0 {
			editDeltaStackReg.mu.Unlock()
			return
		}
		need := newBytes
		if entry := editDeltaStackReg.byKey[key]; entry != nil && entry.hasProvides {
			oldBytes := entry.providesBytes
			if newBytes <= oldBytes {
				entry.provides = rows
				entry.providesBytes = newBytes
				touchStackLRULocked(key)
				editDeltaStackReg.mu.Unlock()
				if diff := oldBytes - newBytes; diff > 0 {
					editDeltaBudget.Release(diff)
				}
				return
			}
			need = newBytes - oldBytes
		}
		editDeltaStackReg.mu.Unlock()
		if allowEvict && need > 0 && !editDeltaBudget.HasHeadroom(need) && !editDeltaKeyInvalidated(key) {
			evictEditDeltaForHeadroom(key, key, need, false)
		}
	}

	var detached []*graph.BaseProjectionCache
	editDeltaStackReg.mu.Lock()
	if editDeltaBudget.Limit() > 0 && !editDeltaKeyInvalidated(key) {
		entry := editDeltaStackReg.byKey[key]
		if entry != nil && entry.hasProvides {
			oldBytes := entry.providesBytes
			if newBytes <= oldBytes {
				entry.provides = rows
				entry.providesBytes = newBytes
				touchStackLRULocked(key)
				if diff := oldBytes - newBytes; diff > 0 {
					editDeltaBudget.Release(diff)
				}
			} else if editDeltaBudget.TryReserve(newBytes - oldBytes) {
				entry.provides = rows
				entry.providesBytes = newBytes
				touchStackLRULocked(key)
			} else if allowEvict {
				entry.provides = nil
				entry.hasProvides = false
				entry.providesBytes = 0
				editDeltaBudget.Release(oldBytes)
				if entry.isEmpty() {
					delete(editDeltaStackReg.byKey, key)
					removeStackKeyFromLRULocked(key)
				}
			}
		} else if allowEvict || entry != nil {
			if editDeltaBudget.TryReserve(newBytes) {
				if entry == nil {
					entry, detached = getOrCreateStackEntryLocked(key)
				} else {
					touchStackLRULocked(key)
				}
				entry.provides = rows
				entry.hasProvides = true
				entry.providesBytes = newBytes
			}
		}
	}
	editDeltaStackReg.mu.Unlock()
	for _, b := range detached {
		b.Detach()
	}
}

// editDeltaProvides is one delta's provides source.
type editDeltaProvides struct {
	view    graph.Store  // the delta's view
	stack   graph.Reader // the immutable stack the rows are kept for
	key     string
	changed []string // graph paths the delta's view answers for itself
	logger  *zap.Logger
	cached  bool
	calls   int
}

// installEditDeltaProvides sets the per-stack provides source on idx's
// resolver. Over a dirty chain (a delta whose view splits its cache below the
// chain), the rows are kept for the stack below the chain: the paths the
// chain speaks for, and the sources of the provides rows its layers carry,
// are answered by the delta's view like the change set's.
func installEditDeltaProvides(idx *Indexer, stack graph.Reader, key string, changedRel []string) *editDeltaProvides {
	if idx == nil || idx.resolver == nil || key == "" || stack == nil {
		return nil
	}
	changed := make([]string, 0, len(changedRel))
	for _, rel := range changedRel {
		changed = append(changed, idx.prefixPath(rel))
	}
	if dw, ok := idx.graph.(*graph.DeltaWriter); ok && dw.ChainLayers() > 0 {
		below, split := dw.ChainSplitBase()
		if !split {
			return nil
		}
		stack = below
		seen := make(map[string]struct{}, len(changed))
		for _, p := range changed {
			seen[p] = struct{}{}
		}
		add := func(p string) {
			if _, dup := seen[p]; !dup && p != "" {
				seen[p] = struct{}{}
				changed = append(changed, p)
			}
		}
		for p := range dw.ChainTouchedPaths() {
			add(p)
		}
		for _, e := range dw.ChainLayerEdgesByKinds([]graph.EdgeKind{graph.EdgeProvides}) {
			add(e.FilePath)
			add(graph.IDFile(e.From))
		}
		sort.Strings(changed)
	}
	o := &editDeltaProvides{view: idx.graph, stack: stack, key: key, changed: changed, logger: idx.logger}
	idx.resolver.SetProvidesRowsSource(o.rows)
	return o
}

// providesRowsOf reads the provides rows sourced in paths from r.
func providesRowsOf(r graph.Reader, paths []string) []providesRow {
	var ids []string
	placed := make(map[string]*graph.Node)
	for _, p := range paths {
		for _, n := range r.GetFileNodes(p) {
			if n != nil && n.ID != "" {
				ids = append(ids, n.ID)
				placed[n.ID] = n
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	var rows []providesRow
	out := r.GetOutEdgesByNodeIDs(ids)
	for _, id := range ids {
		for _, e := range out[id] {
			if e != nil && e.Kind == graph.EdgeProvides {
				rows = append(rows, providesRow{edge: e, repo: placed[id].RepoPrefix, file: placed[id].FilePath})
			}
		}
	}
	return rows
}

// scanProvidesRows is the composed read the resolver makes without a source:
// every provides row of s with its source's placement.
func scanProvidesRows(s graph.Store) []providesRow {
	var edges []*graph.Edge
	sources := make(map[string]struct{})
	for e := range s.EdgesByKind(graph.EdgeProvides) {
		if e != nil {
			edges = append(edges, e)
			sources[e.From] = struct{}{}
		}
	}
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	placements := graph.NodePlacementsByIDs(s, ids)
	rows := make([]providesRow, 0, len(edges))
	for _, e := range edges {
		placement, ok := placements[e.From]
		if !ok || placement.RepoPrefix == "" {
			continue
		}
		rows = append(rows, providesRow{edge: e, repo: placement.RepoPrefix, file: placement.FilePath})
	}
	return rows
}

func (o *editDeltaProvides) rows() map[string][]*graph.Edge {
	started := time.Now()
	o.calls++
	changed := make(map[string]struct{}, len(o.changed))
	for _, p := range o.changed {
		changed[p] = struct{}{}
	}
	_, hit := cachedEditDeltaProvides(o.key)
	// A pre-warm reading the same rows is waited for, not repeated.
	dw, _ := o.view.(*graph.DeltaWriter)
	stackRows := singleFlightValue("provides\x00"+o.key,
		func() ([]providesRow, bool) { return cachedEditDeltaProvides(o.key) },
		func() []providesRow {
			// The stack's own answer, kept for the next delta: read below every
			// layer the rows are not kept for when the delta can split its view,
			// otherwise the view's rows with the change set's rows as the stack
			// holds them.
			if rows, ok := providesRowsBelowChain(dw); ok {
				storeEditDeltaProvides(o.key, rows)
				return rows
			}
			var rows []providesRow
			for _, row := range scanProvidesRows(o.view) {
				if _, mine := changed[row.file]; !mine {
					rows = append(rows, row)
				}
			}
			rows = append(rows, providesRowsOf(o.stack, o.changed)...)
			storeEditDeltaProvides(o.key, rows)
			return rows
		},
	)
	o.cached = hit
	out := make(map[string][]*graph.Edge)
	for _, row := range stackRows {
		if _, mine := changed[row.file]; mine || row.repo == "" {
			continue
		}
		// A layer above the kept stack (the chain's, the delta's own) may
		// hide a row it does not re-derive: its target's identity.
		if dw != nil && !dw.EdgeVisibleAboveChain(row.edge) {
			continue
		}
		out[row.repo] = append(out[row.repo], row.edge)
	}
	for _, row := range providesRowsOf(o.view, o.changed) {
		if row.repo != "" {
			out[row.repo] = append(out[row.repo], row.edge)
		}
	}
	if o.logger != nil {
		o.logger.Info("edit delta: provides rows",
			zap.Bool("stack_cached", hit), zap.Int("stack_rows", len(stackRows)),
			zap.Int64("ms", time.Since(started).Milliseconds()))
	}
	return out
}

// providesRowsBelowChain is scanProvidesRows over the part of dw's stack its
// caches are kept for, placed there; ok is false when dw cannot split its
// view or scan that part.
func providesRowsBelowChain(dw *graph.DeltaWriter) ([]providesRow, bool) {
	if dw == nil {
		return nil, false
	}
	below, ok := dw.ChainSplitBase()
	if !ok {
		return nil, false
	}
	edges, ok := dw.EdgesByKindBelowChain(graph.EdgeProvides)
	if !ok {
		return nil, false
	}
	sources := make(map[string]struct{})
	for _, e := range edges {
		if e != nil {
			sources[e.From] = struct{}{}
		}
	}
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	placed := below.GetNodesByIDs(ids)
	rows := make([]providesRow, 0, len(edges))
	for _, e := range edges {
		if e == nil {
			continue
		}
		n := placed[e.From]
		if n == nil || n.RepoPrefix == "" {
			continue
		}
		rows = append(rows, providesRow{edge: e, repo: n.RepoPrefix, file: n.FilePath})
	}
	return rows, true
}
