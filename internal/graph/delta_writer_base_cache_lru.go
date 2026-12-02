package graph

// Intrusive per-stack LRU eviction for BaseProjectionCache.
//
// Evictable maps are split into two doubly-linked lists under BaseProjectionCache.mu:
//   - edgeLRU: stackBaseAdj, stackLayerAdj, stackRecorded, stackBaseScoped
//   - nonEdgeLRU: imports, stackImports, stackNodes, stackNameRows, stackFacts,
//     stackPlaces, stackPathNodes, stackInIDs
//
// Pinned whole-repo singletons (stackRepos, stackFileIDs, fileIDs) are NOT
// linked into either LRU list and are never evicted intra-stack; they remain
// bounded by whole-stack LRU eviction and Detach().
//
// Phase-3 no-touch invariant:
// Phase-3 duplicate `if _, exists := m[k]; exists { continue }` checks MUST
// never call touchLRULocked. Because touchLRULocked only runs in Phase 1
// (before beginAdmitBatchLocked increments c.batchGen), all entries with
// gen < batch.gen strictly precede all entries with gen == batch.gen in both
// edgeLRU and nonEdgeLRU, making `head == nil || head.gen >= batch.gen` an
// exact O(1) stop condition that prevents same-batch self-cannibalization.

type baseCacheEntryKind uint8

const (
	cacheKindStackBaseAdj baseCacheEntryKind = iota + 1
	cacheKindStackLayerAdj
	cacheKindStackRecorded
	cacheKindStackBaseScoped
	cacheKindImports
	cacheKindStackImports
	cacheKindStackNodes
	cacheKindStackNameRows
	cacheKindStackFacts
	cacheKindStackPlaces
	cacheKindStackPathNodes
	cacheKindStackInIDs
)

type baseCacheLRUElem struct {
	prev, next *baseCacheLRUElem
	key        string
	bytes      int64
	rows       int // used by stackBaseAdj, stackRecorded, stackBaseScoped
	gen        uint64
	level      int32 // used by stackLayerAdj
	kind       baseCacheEntryKind
	flag       bool // dir==1 (incoming) for stackBaseAdj and stackLayerAdj
}

type baseCacheEntry[T any] struct {
	val T
	lru *baseCacheLRUElem
}

type baseCacheLRUList struct {
	head, tail *baseCacheLRUElem
}

func (l *baseCacheLRUList) pushBack(e *baseCacheLRUElem) {
	if e == nil {
		return
	}
	e.prev = l.tail
	e.next = nil
	if l.tail != nil {
		l.tail.next = e
	} else {
		l.head = e
	}
	l.tail = e
}

func (l *baseCacheLRUList) remove(e *baseCacheLRUElem) {
	if e == nil {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	} else if l.head == e {
		l.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else if l.tail == e {
		l.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (l *baseCacheLRUList) moveToBack(e *baseCacheLRUElem) {
	if e == nil || l.tail == e {
		return
	}
	l.remove(e)
	l.pushBack(e)
}

type baseCacheAdmitBatch struct {
	gen          uint64
	edgeBytes    int64
	nonEdgeBytes int64
	rows         int
	rowScan      *baseCacheLRUElem
	rowScanKind  baseCacheEntryKind
	rowScanInit  bool
	allowEvict   bool
}

func (c *BaseProjectionCache) beginAdmitBatchLocked(allowEvict bool) baseCacheAdmitBatch {
	c.batchGen++
	return baseCacheAdmitBatch{gen: c.batchGen, allowEvict: allowEvict}
}

func (c *BaseProjectionCache) linkLRULocked(elem *baseCacheLRUElem, isEdge bool, batch *baseCacheAdmitBatch) {
	elem.gen = batch.gen
	if isEdge {
		c.edgeLRU.pushBack(elem)
		c.evictableEdgeBytes += elem.bytes
		batch.edgeBytes += elem.bytes
		batch.rows += elem.rows
	} else {
		c.nonEdgeLRU.pushBack(elem)
		c.evictableNonEdgeBytes += elem.bytes
		batch.nonEdgeBytes += elem.bytes
	}
}

func (c *BaseProjectionCache) touchLRULocked(e *baseCacheLRUElem, isEdge bool) {
	if e == nil {
		return
	}
	if isEdge {
		c.edgeLRU.moveToBack(e)
	} else {
		c.nonEdgeLRU.moveToBack(e)
	}
}

func (c *BaseProjectionCache) evictElemLocked(e *baseCacheLRUElem, isEdge bool) int64 {
	if isEdge {
		c.edgeLRU.remove(e)
	} else {
		c.nonEdgeLRU.remove(e)
	}
	switch e.kind {
	case cacheKindStackBaseAdj:
		dir := 0
		if e.flag {
			dir = 1
		}
		delete(c.stackBaseAdj[dir], e.key)
		c.stackBaseAdjLen = max(0, c.stackBaseAdjLen-e.rows)
	case cacheKindStackLayerAdj:
		lk := stackLayerAdjacencyKey{level: int(e.level), incoming: e.flag}
		if m := c.stackLayerAdj[lk]; m != nil {
			delete(m, e.key)
			if len(m) == 0 {
				delete(c.stackLayerAdj, lk)
			}
		}
	case cacheKindStackRecorded:
		delete(c.stackRecorded, e.key)
		c.stackRecordedLen = max(0, c.stackRecordedLen-e.rows)
	case cacheKindStackBaseScoped:
		delete(c.stackBaseScoped, e.key)
		c.stackBaseScopedLen = max(0, c.stackBaseScopedLen-e.rows)
	case cacheKindImports:
		delete(c.imports, e.key)
	case cacheKindStackImports:
		delete(c.stackImports, e.key)
	case cacheKindStackNodes:
		delete(c.stackNodes, e.key)
	case cacheKindStackNameRows:
		delete(c.stackNameRows, e.key)
	case cacheKindStackFacts:
		delete(c.stackFacts, e.key)
	case cacheKindStackPlaces:
		delete(c.stackPlaces, e.key)
	case cacheKindStackPathNodes:
		delete(c.stackPathNodes, e.key)
	case cacheKindStackInIDs:
		delete(c.stackInIDs, e.key)
	}
	c.curBytes = max(int64(0), c.curBytes-e.bytes)
	c.bytesAtomic.Store(c.curBytes)
	if isEdge {
		c.edgeBytes = max(int64(0), c.edgeBytes-e.bytes)
		c.edgeBytesAtomic.Store(c.edgeBytes)
		c.evictableEdgeBytes = max(int64(0), c.evictableEdgeBytes-e.bytes)
	} else {
		c.evictableNonEdgeBytes = max(int64(0), c.evictableNonEdgeBytes-e.bytes)
	}
	c.intraEvictions.Add(1)
	c.budget.RecordIntraEviction()
	return e.bytes
}

func (c *BaseProjectionCache) popEdgeHeadLocked(batch *baseCacheAdmitBatch) (int64, bool) {
	head := c.edgeLRU.head
	if head == nil || (batch != nil && head.gen >= batch.gen) {
		return 0, false
	}
	if batch != nil && batch.rowScan == head {
		batch.rowScan = head.next
	}
	return c.evictElemLocked(head, true), true
}

func (c *BaseProjectionCache) popNonEdgeHeadLocked(batch *baseCacheAdmitBatch) (int64, bool) {
	head := c.nonEdgeLRU.head
	if head == nil || (batch != nil && head.gen >= batch.gen) {
		return 0, false
	}
	return c.evictElemLocked(head, false), true
}

func (c *BaseProjectionCache) popNextEvictableLocked(preferEdge bool, batch *baseCacheAdmitBatch) (int64, bool) {
	if preferEdge {
		if f, ok := c.popEdgeHeadLocked(batch); ok {
			return f, true
		}
		return c.popNonEdgeHeadLocked(batch)
	}
	if f, ok := c.popNonEdgeHeadLocked(batch); ok {
		return f, true
	}
	return c.popEdgeHeadLocked(batch)
}

func (c *BaseProjectionCache) canReachBytesLocked(n int64, isEdge bool, batch *baseCacheAdmitBatch) bool {
	if c.detached || c.maxBytes <= 0 || n < 0 || n > c.maxBytes || (isEdge && n > c.maxEdgeBytes) {
		return false
	}
	var batchEdge, batchNonEdge int64
	if batch != nil {
		batchEdge = batch.edgeBytes
		batchNonEdge = batch.nonEdgeBytes
	}
	availEdgeEvict := max(int64(0), c.evictableEdgeBytes-batchEdge)
	availNonEdgeEvict := max(int64(0), c.evictableNonEdgeBytes-batchNonEdge)
	totalEvict := availEdgeEvict + availNonEdgeEvict
	if isEdge && c.edgeBytes-(c.maxEdgeBytes-n) > availEdgeEvict {
		return false
	}
	if c.curBytes-(c.maxBytes-n) > totalEvict {
		return false
	}
	if c.budget != nil {
		lim := c.budget.Limit()
		if lim <= 0 || n > lim {
			return false
		}
		if c.budget.Used()-(lim-n) > totalEvict {
			return false
		}
	}
	return true
}

// ensureEdgeRowCapLocked verifies or reclaims row-cap headroom for one of the
// three row-capped edge maps (stackBaseAdj, stackRecorded, stackBaseScoped)
// before tryAdmitLocked. Interactive edits (allowEvict==true) evict older-batch
// entries of the same map with rows > 0 (preserving 0-row negative entries) via
// an amortized O(N) cursor on batch.rowScan; speculative fills (allowEvict==false)
// stop without evicting.
func (c *BaseProjectionCache) ensureEdgeRowCapLocked(kind baseCacheEntryKind, curRows *int, maxRows, needRows int, cost int64, batch *baseCacheAdmitBatch) bool {
	if needRows < 0 || maxRows <= 0 || needRows > maxRows {
		return false
	}
	if *curRows <= maxRows && needRows <= maxRows-*curRows {
		return true
	}
	if batch == nil || !batch.allowEvict {
		return false
	}
	if batch.rows > maxRows-needRows {
		return false
	}
	if !c.canReachBytesLocked(cost, true, batch) {
		return false
	}
	if !batch.rowScanInit || batch.rowScanKind != kind {
		batch.rowScan = c.edgeLRU.head
		batch.rowScanKind = kind
		batch.rowScanInit = true
	}
	e := batch.rowScan
	var freed int64
	for e != nil && e.gen < batch.gen && *curRows > maxRows-needRows {
		next := e.next
		if e.kind == kind && e.rows > 0 {
			freed += c.evictElemLocked(e, true)
		}
		e = next
	}
	batch.rowScan = e
	if c.budget != nil && freed > 0 {
		c.budget.Release(freed)
	}
	return *curRows <= maxRows && needRows <= maxRows-*curRows
}
