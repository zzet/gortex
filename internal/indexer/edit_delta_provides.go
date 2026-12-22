package indexer

import (
	"slices"
	"sort"
	"strings"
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
//
// Over a dirty chain the kept rows hold every provides edge below the chain,
// including those whose source no layer there places, indexed by the paths
// they name. A delta revisits only the kept rows the layers above that stack
// (the chain's and its own) speak for, adds the edges those layers carry from
// their edge scans, and places only those sources through its own view: a
// chain layer can place a source outside the paths it covers, and reading the
// chain's paths through the view's adjacency costs a read per node on every
// save.

type providesRow struct {
	edge *graph.Edge
	repo string // empty when the stack does not place the source
	file string // the source node's file
}

// providesStack is a stack's kept provides answer. With an index, rows hold
// every provides edge of the stack (an unplaced source's with an empty repo),
// sorted by recorded path; without one they hold the placed rows alone, which
// a chained delta cannot compose.
type providesStack struct {
	rows  []providesRow
	index *providesIndex
}

func (s providesStack) complete() bool { return s.index != nil }

// providesIndex is a complete stack's rows as a chained delta reads them. It
// is immutable once built and shared by every delta over the stack.
type providesIndex struct {
	byRepo   map[string][]*graph.Edge // placed rows by repository, read-only
	repoPos  []int32                  // a row's position in byRepo, -1 unplaced
	bySource []int32                  // rows by their source's path key; nil when it is every row's recorded path
	byTarget []int32                  // rows by their target's path key
	unplaced []int32
}

// newProvidesStack indexes every provides edge of a stack, each placed there.
func newProvidesStack(rows []providesRow) providesStack {
	slices.SortFunc(rows, func(a, b providesRow) int { return strings.Compare(a.edge.FilePath, b.edge.FilePath) })
	x := &providesIndex{byRepo: make(map[string][]*graph.Edge), repoPos: make([]int32, len(rows))}
	sources := make([]string, len(rows))
	targets := make([]string, len(rows))
	sameSource := true
	for i, row := range rows {
		if row.repo == "" {
			x.repoPos[i] = -1
			x.unplaced = append(x.unplaced, int32(i))
		} else {
			x.repoPos[i] = int32(len(x.byRepo[row.repo]))
			x.byRepo[row.repo] = append(x.byRepo[row.repo], row.edge)
		}
		sources[i], targets[i] = providesSourceKey(row), providesTargetKey(row)
		if sources[i] != row.edge.FilePath {
			sameSource = false
		}
	}
	for repo, edges := range x.byRepo {
		x.byRepo[repo] = edges[:len(edges):len(edges)]
	}
	order := func(keys []string) []int32 {
		out := make([]int32, len(keys))
		for i := range out {
			out[i] = int32(i)
		}
		slices.SortFunc(out, func(a, b int32) int { return strings.Compare(keys[a], keys[b]) })
		return out
	}
	if !sameSource {
		x.bySource = order(sources)
	}
	x.byTarget = order(targets)
	return providesStack{rows: rows, index: x}
}

func providesSourceKey(row providesRow) string { return graph.IdentityPathKey(row.edge.From) }
func providesTargetKey(row providesRow) string { return graph.IdentityPathKey(row.edge.To) }

// touched appends the positions of the rows whose recorded path, source key
// or target key is one of keys.
func (s providesStack) touched(keys map[string]struct{}, out []int32) []int32 {
	rows := s.rows
	for key := range keys {
		for i := sort.Search(len(rows), func(i int) bool { return rows[i].edge.FilePath >= key }); i < len(rows) && rows[i].edge.FilePath == key; i++ {
			out = append(out, int32(i))
		}
		for _, by := range []struct {
			order []int32
			key   func(providesRow) string
		}{{s.index.bySource, providesSourceKey}, {s.index.byTarget, providesTargetKey}} {
			order := by.order
			for i := sort.Search(len(order), func(i int) bool { return by.key(rows[order[i]]) >= key }); i < len(order) && by.key(rows[order[i]]) == key; i++ {
				out = append(out, order[i])
			}
		}
	}
	return out
}

func cachedEditDeltaProvides(key string) (providesStack, bool) {
	if editDeltaBudget.Limit() <= 0 {
		return providesStack{}, false
	}
	editDeltaStackReg.mu.Lock()
	defer editDeltaStackReg.mu.Unlock()
	if entry := editDeltaStackReg.byKey[key]; entry != nil && entry.hasProvides {
		touchStackLRULocked(key)
		return entry.provides, true
	}
	return providesStack{}, false
}

// storeEditDeltaProvides keeps the placed rows alone (an incomplete stack).
func storeEditDeltaProvides(key string, rows []providesRow) {
	storeEditDeltaProvidesStack(key, providesStack{rows: rows}, true)
}

func storeEditDeltaProvidesWithEvict(key string, rows []providesRow, allowEvict bool) {
	storeEditDeltaProvidesStack(key, providesStack{rows: rows}, allowEvict)
}

func storeEditDeltaProvidesStack(key string, stack providesStack, allowEvict bool) {
	newBytes := estimateProvidesStackBytes(key, stack)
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
			entry.provides = providesStack{}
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
				entry.provides = stack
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
				entry.provides = stack
				entry.providesBytes = newBytes
				touchStackLRULocked(key)
				if diff := oldBytes - newBytes; diff > 0 {
					editDeltaBudget.Release(diff)
				}
			} else if editDeltaBudget.TryReserve(newBytes - oldBytes) {
				entry.provides = stack
				entry.providesBytes = newBytes
				touchStackLRULocked(key)
			} else if allowEvict {
				entry.provides = providesStack{}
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
				entry.provides = stack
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
// resolver. Over a dirty chain the rows are kept for the stack below the
// chain, so a delta whose view cannot split its cache there has none.
func installEditDeltaProvides(idx *Indexer, stack graph.Reader, key string, changedRel []string) *editDeltaProvides {
	if idx == nil || idx.resolver == nil || key == "" || stack == nil {
		return nil
	}
	if dw, ok := idx.graph.(*graph.DeltaWriter); ok && dw.ChainLayers() > 0 {
		if _, split := dw.ChainSplitBase(); !split {
			return nil
		}
	}
	changed := make([]string, 0, len(changedRel))
	for _, rel := range changedRel {
		changed = append(changed, idx.prefixPath(rel))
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
	var rows []providesRow
	for _, row := range scanProvidesEdges(s) {
		if row.repo != "" {
			rows = append(rows, row)
		}
	}
	return rows
}

// scanProvidesEdges is every provides edge of s, each placed through s; an
// edge whose source s does not place keeps an empty repo.
func scanProvidesEdges(s graph.Store) []providesRow {
	var edges []*graph.Edge
	for e := range s.EdgesByKind(graph.EdgeProvides) {
		if e != nil {
			edges = append(edges, e)
		}
	}
	return placeProvidesEdges(s, edges)
}

// placeProvidesEdges places the sources of non-nil edges through s.
func placeProvidesEdges(s graph.Store, edges []*graph.Edge) []providesRow {
	sources := make(map[string]struct{})
	for _, e := range edges {
		sources[e.From] = struct{}{}
	}
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	placements := graph.NodePlacementsByIDs(s, ids)
	rows := make([]providesRow, 0, len(edges))
	for _, e := range edges {
		placement := placements[e.From]
		rows = append(rows, providesRow{edge: e, repo: placement.RepoPrefix, file: placement.FilePath})
	}
	return rows
}

func (o *editDeltaProvides) rows() map[string][]*graph.Edge {
	started := time.Now()
	o.calls++
	dw, _ := o.view.(*graph.DeltaWriter)
	if dw != nil && dw.ChainLayers() > 0 {
		return o.chainRows(dw, started)
	}
	changed := make(map[string]struct{}, len(o.changed))
	for _, p := range o.changed {
		changed[p] = struct{}{}
	}
	_, hit := cachedEditDeltaProvides(o.key)
	// A pre-warm reading the same rows is waited for, not repeated.
	stack := singleFlightValue("provides\x00"+o.key,
		func() (providesStack, bool) { return cachedEditDeltaProvides(o.key) },
		func() providesStack {
			// The stack's own answer, kept for the next delta: read below every
			// layer the rows are not kept for when the delta can split its view,
			// otherwise the view's rows with the change set's rows as the stack
			// holds them.
			if stack, ok := providesRowsBelowChain(dw); ok {
				storeEditDeltaProvidesStack(o.key, stack, true)
				return stack
			}
			var rows []providesRow
			for _, row := range scanProvidesRows(o.view) {
				if _, mine := changed[row.file]; !mine {
					rows = append(rows, row)
				}
			}
			rows = append(rows, providesRowsOf(o.stack, o.changed)...)
			storeEditDeltaProvides(o.key, rows)
			return providesStack{rows: rows}
		},
	)
	o.cached = hit
	out := make(map[string][]*graph.Edge)
	for _, row := range stack.rows {
		if _, mine := changed[row.file]; mine || row.repo == "" {
			continue
		}
		// A layer above the kept stack (the delta's own) may hide a row it
		// does not re-derive: its target's identity.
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
	o.log(hit, len(stack.rows), started)
	return out
}

// chainRows is rows over a dirty chain: the kept rows below the chain, with
// the ones a layer above speaks for re-read (dropped when a layer hides them,
// placed through the delta's view when a layer speaks for their source), then
// the edges those layers add. The chain's paths need no adjacency read.
func (o *editDeltaProvides) chainRows(dw *graph.DeltaWriter, started time.Time) map[string][]*graph.Edge {
	complete := func() (providesStack, bool) {
		stack, ok := cachedEditDeltaProvides(o.key)
		return stack, ok && stack.complete()
	}
	_, hit := complete()
	stack := singleFlightValue("provides\x00"+o.key, complete, func() providesStack {
		stack, ok := providesRowsBelowChain(dw)
		if ok {
			storeEditDeltaProvidesStack(o.key, stack, true)
		}
		return stack
	})
	o.cached = hit
	out := make(map[string][]*graph.Edge)
	if !stack.complete() {
		// The stack below the chain could not be read (or a leader kept its
		// placed rows alone): the view's own scan, never kept for the stack.
		for _, row := range scanProvidesRows(o.view) {
			out[row.repo] = append(out[row.repo], row.edge)
		}
		o.log(hit, len(stack.rows), started)
		return out
	}
	// The rows a layer above may speak for: those naming a path it speaks
	// for, every row when a layer cannot list that, and the unplaced rows.
	var revisit []int32
	keys, listed := dw.PathKeysAboveChain()
	if listed {
		revisit = stack.touched(keys, revisit)
	} else {
		revisit = make([]int32, len(stack.rows))
		for i := range revisit {
			revisit[i] = int32(i)
		}
	}
	revisit = append(revisit, stack.index.unplaced...)
	slices.Sort(revisit)
	revisit = slices.Compact(revisit)
	sourceAbove := func(id string) bool {
		if !listed {
			return dw.IdentityAboveChain(id)
		}
		_, ok := keys[graph.IdentityPathKey(id)]
		return ok
	}
	dropped := make(map[string][]int32) // positions in byRepo, ascending
	var kept []providesRow
	var place []*graph.Edge
	for _, pos := range revisit {
		row := stack.rows[pos]
		if p := stack.index.repoPos[pos]; p >= 0 {
			dropped[row.repo] = append(dropped[row.repo], p)
		}
		switch {
		case !dw.EdgeVisibleAboveChain(row.edge):
		case row.repo == "" || sourceAbove(row.edge.From):
			place = append(place, row.edge)
		default:
			kept = append(kept, row)
		}
	}
	place = append(place, dw.EdgesByKindAboveChain(graph.EdgeProvides)...)
	for repo, edges := range stack.index.byRepo {
		drop := dropped[repo]
		if len(drop) == 0 {
			out[repo] = edges // shared and read-only; an append copies it
			continue
		}
		rest := make([]*graph.Edge, 0, len(edges)-len(drop))
		from := 0
		for _, p := range drop {
			rest = append(rest, edges[from:p]...)
			from = int(p) + 1
		}
		out[repo] = append(rest, edges[from:]...)
	}
	for _, row := range kept {
		out[row.repo] = append(out[row.repo], row.edge)
	}
	for _, row := range placeProvidesEdges(o.view, place) {
		if row.repo != "" {
			out[row.repo] = append(out[row.repo], row.edge)
		}
	}
	o.log(hit, len(stack.rows), started)
	return out
}

func (o *editDeltaProvides) log(hit bool, stackRows int, started time.Time) {
	if o.logger != nil {
		o.logger.Info("edit delta: provides rows",
			zap.Bool("stack_cached", hit), zap.Int("stack_rows", stackRows),
			zap.Int64("ms", time.Since(started).Milliseconds()))
	}
}

// providesRowsBelowChain is every provides edge of the part of dw's stack its
// caches are kept for, each placed there (an empty repo when it is not); ok
// is false when dw cannot split its view or scan that part.
func providesRowsBelowChain(dw *graph.DeltaWriter) (providesStack, bool) {
	if dw == nil {
		return providesStack{}, false
	}
	below, ok := dw.ChainSplitBase()
	if !ok {
		return providesStack{}, false
	}
	edges, ok := dw.EdgesByKindBelowChain(graph.EdgeProvides)
	if !ok {
		return providesStack{}, false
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
		row := providesRow{edge: e}
		if n := placed[e.From]; n != nil {
			row.repo, row.file = n.RepoPrefix, n.FilePath
		}
		rows = append(rows, row)
	}
	return newProvidesStack(rows), true
}
