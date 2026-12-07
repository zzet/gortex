package graph

// A layer below the delta is immutable for the stack, so its adjacency by
// identity is the same for every delta over the stack: with a per-stack
// projection cache installed, a layer of the part the cache is kept for has
// it kept there, per layer (by its level in the stack) and direction, instead
// of per delta.

// stackLayerAdjacencyKey names one layer below the delta and a direction.
type stackLayerAdjacencyKey struct {
	level    int
	incoming bool
}

// stackLayerAdjacency answers a layer's adjacency batch from the stack's
// cache, reading and keeping the identities not kept yet. ok is false when no
// stack cache is installed, caching is disabled/detached, or l is not a layer
// below the delta.
func (dw *DeltaWriter) stackLayerAdjacency(l OverlayLayerReader, p OverlayLayerProjectionReader, ids []string, incoming bool) (map[string][]*Edge, bool) {
	c := dw.baseCache
	if c == nil || c.maxBytes <= 0 || c.detachedAtomic.Load() || l == OverlayLayerReader(dw.layer) {
		return nil, false
	}
	// Only a layer of the part of the stack the cache is kept for: the
	// layers above it (a dirty chain) differ between deltas over the same
	// cache.
	s := dw.stack()
	k, ok := dw.cacheSplit(s)
	if !ok {
		return nil, false
	}
	level := -1
	for i, layer := range s.layers[:k] {
		if layer == l {
			level = i
			break
		}
	}
	if level < 0 {
		return nil, false
	}
	key := stackLayerAdjacencyKey{level: level, incoming: incoming}
	seen := make(map[string]struct{}, len(ids))
	out := make(map[string][]*Edge, len(ids))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return nil, false
	}
	var known map[string]baseCacheEntry[[]*Edge]
	if c.stackLayerAdj != nil {
		known = c.stackLayerAdj[key]
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if entry, ok := known[id]; ok {
			c.touchLRULocked(entry.lru, true)
			if len(entry.val) > 0 {
				out[id] = entry.val
			}
			continue
		}
		missing = append(missing, id)
	}
	c.stackLayerAdjHit += len(seen) - len(missing)
	c.stackLayerAdjMis += len(missing)
	c.mu.Unlock()
	if len(missing) == 0 {
		return out, true
	}

	// Check per-delta spillover before querying SQLite so repeated reads of
	// unadmitted IDs within the same delta hit SQLite at most once.
	dw.nameIndexMu.Lock()
	if cache := dw.adjacencyCache[l]; cache != nil {
		spill := cache.out
		if incoming {
			spill = cache.in
		}
		if len(spill) > 0 {
			remaining := missing[:0]
			for _, id := range missing {
				if edges, ok := spill[id]; ok {
					if len(edges) > 0 {
						out[id] = edges
					}
					continue
				}
				remaining = append(remaining, id)
			}
			missing = remaining
		}
	}
	dw.nameIndexMu.Unlock()
	if len(missing) == 0 {
		return out, true
	}

	var fetched map[string][]*Edge
	if incoming {
		fetched = p.LayerInEdgesByNodeIDs(missing)
	} else {
		fetched = p.LayerOutEdgesByNodeIDs(missing)
	}
	vals := make([][]*Edge, len(missing))
	n := 0
	for i, id := range missing {
		edges := fetched[id]
		n += len(edges)
		if len(edges) > 0 {
			out[id] = edges
		}
		if edges == nil {
			edges = []*Edge{}
		}
		vals[i] = edges
	}
	if incoming {
		dw.noteLayerRowsFor("in_edges_by_ids", n)
	} else {
		dw.noteLayerRowsFor("out_edges_by_ids", n)
	}

	spillUnadmitted := func(indices []int) {
		if len(indices) == 0 {
			return
		}
		dw.nameIndexMu.Lock()
		if dw.adjacencyCache == nil {
			dw.adjacencyCache = make(map[OverlayLayerReader]*layerAdjacencyCache)
		}
		cache := dw.adjacencyCache[l]
		if cache == nil {
			cache = &layerAdjacencyCache{out: make(map[string][]*Edge), in: make(map[string][]*Edge)}
			dw.adjacencyCache[l] = cache
		}
		target := cache.out
		if incoming {
			target = cache.in
		}
		for _, idx := range indices {
			target[missing[idx]] = vals[idx]
		}
		dw.nameIndexMu.Unlock()
	}

	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		all := make([]int, len(missing))
		for i := range all {
			all[i] = i
		}
		spillUnadmitted(all)
		return out, true
	}

	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(true)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, id := range missing {
		cost := EstimateMapEntryBytes(len(id)) + EstimateEdgesBytes(vals[i])
		costs[i] = cost
		if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, true, false, !dw.speculativeCacheFill)
	}

	var unadmitted []int
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		all := make([]int, len(missing))
		for i := range all {
			all[i] = i
		}
		spillUnadmitted(all)
		return out, true
	}
	batch := c.beginAdmitBatchLocked(!dw.speculativeCacheFill)
	for i, id := range missing {
		if c.stackLayerAdj != nil {
			if m := c.stackLayerAdj[key]; m != nil {
				if _, exists := m[id]; exists {
					continue
				}
			}
		}
		if !c.tryAdmitLocked(costs[i], true, &batch) {
			unadmitted = append(unadmitted, i)
			continue
		}
		if c.stackLayerAdj == nil {
			c.stackLayerAdj = make(map[stackLayerAdjacencyKey]map[string]baseCacheEntry[[]*Edge])
		}
		curKnown := c.stackLayerAdj[key]
		if curKnown == nil {
			curKnown = make(map[string]baseCacheEntry[[]*Edge])
			c.stackLayerAdj[key] = curKnown
		}
		elem := &baseCacheLRUElem{
			key:   id,
			bytes: costs[i],
			level: int32(level),
			kind:  cacheKindStackLayerAdj,
			flag:  incoming,
		}
		curKnown[id] = baseCacheEntry[[]*Edge]{val: vals[i], lru: elem}
		c.linkLRULocked(elem, true, &batch)
	}
	c.mu.Unlock()
	spillUnadmitted(unadmitted)
	return out, true
}

// StackLayerAdjacencyStats reports the stack-level layer adjacency hits and
// misses (identities).
func (c *BaseProjectionCache) StackLayerAdjacencyStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackLayerAdjHit, c.stackLayerAdjMis
}
