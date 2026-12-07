package graph

// The view below's recorded edges per path, kept per stack.
//
// The resolver reads the edges recorded at a path (RecordedEdgesAt) for the
// changed files' callers and dependents — paths the delta does not cover —
// several times per delta (the detached-pending scan, the outgoing
// frontier), and every read runs one statement per layer of the stack and
// one at the bottom store. The stack below a delta is immutable, so its
// answer at a path is too: it is read once per stack and path, and only the
// layers above the kept part (the dirty chain's and the delta's own: their
// hiding of lower rows and their own rows) are applied per read, by the same
// composition as before.

// stackRecordedEdgesMaxRows bounds the rows the cache retains. Interactive
// edits (allowEvict == true) evict older-batch entries of this map before
// refusing; speculative fills (allowEvict == false) stop without evicting.
// Kept as a package var so unit tests can temporarily lower it with t.Cleanup.
var stackRecordedEdgesMaxRows = 400_000

// stackRecordedEdgesAt answers paths from the cache, loading the missing
// ones in one call. Rows are shared: callers must not modify them.
func (c *BaseProjectionCache) stackRecordedEdgesAt(paths []string, allowEvict bool, load func([]string) []*Edge) []*Edge {
	var out []*Edge
	seen := make(map[string]struct{}, len(paths))
	var missing []string
	c.mu.Lock()
	curRows := c.stackRecordedLen
	if c.detached || c.maxBytes <= 0 {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			missing = append(missing, p)
		}
		c.stackRecordedMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			if entry, ok := c.stackRecorded[p]; ok {
				c.touchLRULocked(entry.lru, true)
				out = append(out, entry.val...)
				c.stackRecordedHit++
				continue
			}
			missing = append(missing, p)
		}
		c.stackRecordedMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out
	}
	loaded := load(missing)
	out = append(out, loaded...)
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out
	}
	byPath := make(map[string][]*Edge, len(missing))
	for _, p := range missing {
		byPath[p] = nil
	}
	for _, e := range loaded {
		if e == nil {
			continue
		}
		if _, asked := byPath[e.FilePath]; asked {
			byPath[e.FilePath] = append(byPath[e.FilePath], e)
		}
	}
	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(true)
	remRows := max(0, stackRecordedEdgesMaxRows-curRows)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, p := range missing {
		rows := byPath[p]
		cost := EstimateMapEntryBytes(len(p)) + EstimateEdgesBytes(rows)
		costs[i] = cost
		if len(rows) <= remRows && cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
			remRows -= len(rows)
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, true, false, allowEvict)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	for i, p := range missing {
		if c.stackRecorded != nil {
			if _, exists := c.stackRecorded[p]; exists {
				continue
			}
		}
		rows := byPath[p]
		if !c.ensureEdgeRowCapLocked(cacheKindStackRecorded, &c.stackRecordedLen, stackRecordedEdgesMaxRows, len(rows), costs[i], &batch) {
			continue
		}
		if !c.tryAdmitLocked(costs[i], true, &batch) {
			continue
		}
		if c.stackRecorded == nil {
			c.stackRecorded = make(map[string]baseCacheEntry[[]*Edge])
		}
		elem := &baseCacheLRUElem{
			key:   p,
			bytes: costs[i],
			rows:  len(rows),
			kind:  cacheKindStackRecorded,
		}
		c.stackRecorded[p] = baseCacheEntry[[]*Edge]{val: rows, lru: elem}
		c.stackRecordedLen += len(rows)
		c.linkLRULocked(elem, true, &batch)
	}
	c.mu.Unlock()
	return out
}

// StackRecordedEdgeStats reports the per-path recorded-edge reads served
// from, and loaded into, the stack's cache.
func (c *BaseProjectionCache) StackRecordedEdgeStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackRecordedHit, c.stackRecordedMis
}

// stackRecordedBelow is the view below's recorded-edge reader with its
// answers kept per stack.
type stackRecordedBelow struct {
	cache      *BaseProjectionCache
	inner      RecordedEdgeReader
	allowEvict bool
}

func (r stackRecordedBelow) RecordedEdgesAt(paths []string) []*Edge {
	uniq := UniqueRecordingPaths(paths)
	if len(uniq) == 0 {
		return nil
	}
	return r.cache.stackRecordedEdgesAt(uniq, r.allowEvict, r.inner.RecordedEdgesAt)
}

// stackRecordedEdges is the delta's recorded-edge reader over the cached
// part of the stack (below the dirty chain the delta stands on, or below the
// delta's own layer), or false when no stack cache is installed. Every level
// above the cached part is composed over it per read, as the view composes
// it.
func (dw *DeltaWriter) stackRecordedEdges() (RecordedEdgeReader, bool) {
	if dw.baseCache == nil || dw.view == nil || dw.view.layer == nil {
		return nil, false
	}
	s := dw.stack()
	k, ok := dw.cacheSplit(s)
	if !ok {
		return nil, false
	}
	levels := dw.viewLevels()
	if len(levels) != len(s.layers) || levels[len(levels)-1] != dw.view {
		return nil, false
	}
	below, ok := RecordedEdgesOf(levels[k].base)
	if !ok {
		return nil, false
	}
	var reader RecordedEdgeReader = stackRecordedBelow{cache: dw.baseCache, inner: below, allowEvict: !dw.speculativeCacheFill}
	for i, v := range levels[k:] {
		if k+i == len(levels)-1 {
			reader = overlaidRecordedEdges{view: v, base: reader}
			continue
		}
		reader = chainRecordedLevel{dw: dw, view: v, base: reader}
	}
	return reader, true
}
