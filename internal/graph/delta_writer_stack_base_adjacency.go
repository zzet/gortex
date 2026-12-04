package graph

// The bottom store's adjacency, kept per stack.
//
// A composed adjacency read (composedEdgesByNodeIDs) takes the bottom store's
// rows for the identities, then each layer's (kept per stack by
// stackLayerAdjacency), and filters them by the stack's visibility. Under a
// per-stack projection cache the bottom store is the stack's immutable base
// generation, so its rows for an identity are the same for every delta over
// the stack: they are kept here, unfiltered, and filtered against the full
// stack (the delta's own layer included) at every read. A per-save pass that
// evaluates the same receiver-call closure on every save of a file (the
// capability pass) then reads the bottom store once per identity per stack.

// maxStackBaseAdjacencyRows bounds the kept rows. Interactive edits
// (allowEvict == true) evict older-batch entries of this map before refusing;
// speculative fills (allowEvict == false) stop without evicting. Kept as a
// package var so unit tests can temporarily lower it with t.Cleanup.
var maxStackBaseAdjacencyRows = 500_000

// stackBaseAdjacency answers the bottom store's adjacency for ids from the
// per-stack cache, reading and keeping the missing ones through load. ok is
// false when no per-stack cache is installed (the caller reads directly).
func (dw *DeltaWriter) stackBaseAdjacency(ids []string, incoming bool, load func([]string) map[string][]*Edge) (map[string][]*Edge, bool) {
	c := dw.baseCache
	if c == nil {
		return nil, false
	}
	dir := 0
	if incoming {
		dir = 1
	}
	seen := make(map[string]struct{}, len(ids))
	var missing []string
	out := make(map[string][]*Edge, len(ids))
	c.mu.Lock()
	curRows := c.stackBaseAdjLen
	if c.detached || c.maxBytes <= 0 {
		for _, id := range ids {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			missing = append(missing, id)
		}
		c.stackBaseAdjMis += len(missing)
		c.mu.Unlock()
	} else {
		known := c.stackBaseAdj[dir]
		for _, id := range ids {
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
		c.stackBaseAdjHit += len(seen) - len(missing)
		c.stackBaseAdjMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out, true
	}
	fetched := load(missing)
	vals := make([][]*Edge, len(missing))
	for i, id := range missing {
		edges := fetched[id]
		if len(edges) > 0 {
			out[id] = edges
		}
		if edges == nil {
			edges = []*Edge{}
		}
		vals[i] = edges
	}
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out, true
	}
	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(true)
	remRows := max(0, maxStackBaseAdjacencyRows-curRows)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, id := range missing {
		cost := EstimateMapEntryBytes(len(id)) + EstimateEdgesBytes(vals[i])
		costs[i] = cost
		if len(vals[i]) <= remRows && cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
			remRows -= len(vals[i])
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, true, false, !dw.speculativeCacheFill)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out, true
	}
	batch := c.beginAdmitBatchLocked(!dw.speculativeCacheFill)
	for i, id := range missing {
		if known := c.stackBaseAdj[dir]; known != nil {
			if _, exists := known[id]; exists {
				continue
			}
		}
		if !c.ensureEdgeRowCapLocked(cacheKindStackBaseAdj, &c.stackBaseAdjLen, maxStackBaseAdjacencyRows, len(vals[i]), costs[i], &batch) {
			continue
		}
		if !c.tryAdmitLocked(costs[i], true, &batch) {
			continue
		}
		known := c.stackBaseAdj[dir]
		if known == nil {
			known = make(map[string]baseCacheEntry[[]*Edge])
			c.stackBaseAdj[dir] = known
		}
		elem := &baseCacheLRUElem{
			key:   id,
			bytes: costs[i],
			rows:  len(vals[i]),
			kind:  cacheKindStackBaseAdj,
			flag:  dir == 1,
		}
		known[id] = baseCacheEntry[[]*Edge]{val: vals[i], lru: elem}
		c.stackBaseAdjLen += len(vals[i])
		c.linkLRULocked(elem, true, &batch)
	}
	c.mu.Unlock()
	return out, true
}

// StackBaseAdjacencyStats reports the per-stack bottom-store adjacency hits
// and misses (identities).
func (c *BaseProjectionCache) StackBaseAdjacencyStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackBaseAdjHit, c.stackBaseAdjMis
}
