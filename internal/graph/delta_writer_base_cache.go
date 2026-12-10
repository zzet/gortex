package graph

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// DefaultBaseProjectionCacheMaxBytes is the default per-cache byte ceiling for
// standalone NewBaseProjectionCache() instances without an external budget.
const DefaultBaseProjectionCacheMaxBytes int64 = 256 << 20

// BaseProjectionCache memoizes answers the store at the bottom of a delta's
// stack gives to the resolver's per-pass indexes: each caller file's direct
// import targets (ProjectImportAdjacency) and the file identities of a set of
// repositories (FileNodeIdentitiesSeq, the directory index). The bottom store
// of a delta over an immutable generation stack answers them identically for
// every delta over that stack, so the indexer keeps one cache per stack and
// hands it to each delta (SetBaseProjectionCache). Only the bottom store's
// raw answers are kept: the layers above it and the delta's own rows are
// composed over them live, exactly as without the cache.
type BaseProjectionCache struct {
	mu                    sync.Mutex
	maxBytes              int64
	maxEdgeBytes          int64
	curBytes              int64
	edgeBytes             int64
	bytesAtomic           atomic.Int64
	edgeBytesAtomic       atomic.Int64
	detached              bool
	detachedAtomic        atomic.Bool
	budget                *ProjectionCacheBudget
	onPressure            func(need int64) int64
	edgeLRU               baseCacheLRUList
	nonEdgeLRU            baseCacheLRUList
	evictableEdgeBytes    int64
	evictableNonEdgeBytes int64
	batchGen              uint64
	intraEvictions        atomic.Int64

	imports   map[string]baseCacheEntry[[]string]
	fileIDs   map[string][]FileNodeIdentity
	hits      int
	misses    int
	importHit int
	importMis int
	// stackImports is the stack-level answer (the layers below the delta
	// composed over the bottom store), per caller path.
	stackImports   map[string]baseCacheEntry[stackImportEntry]
	stackImportHit int
	stackImportMis int
	// stackFileIDs is the stack-level directory-index answer per repository
	// set.
	stackFileIDs map[string][]FileNodeIdentity
	stackFileHit int
	stackFileMis int
	// stackNodes is the stack-level per-file node answer of one kind set.
	stackNodes   map[string]baseCacheEntry[[]*Node]
	stackNodeHit int
	stackNodeMis int
	// stackNameRows is the stack-level name answer per scope and name.
	stackNameRows map[string]baseCacheEntry[[]*Node]
	stackNameHit  int
	stackNameMis  int
	// stackFacts is the stack's reference facts per repository and target.
	stackFacts   map[string]baseCacheEntry[[]RefFact]
	stackFactHit int
	stackFactMis int
	// stackPlaces is the stack's node placement per identity (nil: absent).
	stackPlaces   map[string]baseCacheEntry[*NodePlacement]
	stackPlaceHit int
	stackPlaceMis int
	// stackRepos is the stack's repository listing.
	stackRepos     []string
	stackReposRead bool
	// stackLayerAdj is each layer below the delta's adjacency by identity
	// (delta_writer_stack_layer_adjacency.go).
	stackLayerAdj    map[stackLayerAdjacencyKey]map[string]baseCacheEntry[[]*Edge]
	stackLayerAdjHit int
	stackLayerAdjMis int
	// stackInIDs is the incoming identities below the delta per target
	// identity (delta_writer_in_identities.go).
	stackInIDs   map[string]baseCacheEntry[[]EdgeIdentity]
	stackInIDHit int
	stackInIDMis int
	// stackPathNodes is the file nodes below the delta per path
	// (delta_writer_compose.go stackComposedFileNodes).
	stackPathNodes map[string]baseCacheEntry[[]*Node]
	stackPathHit   int
	stackPathMis   int
	// stackBaseAdj is the bottom store's adjacency by identity and direction
	// (delta_writer_stack_base_adjacency.go).
	stackBaseAdj    [2]map[string]baseCacheEntry[[]*Edge]
	stackBaseAdjHit int
	stackBaseAdjMis int
	stackBaseAdjLen int
	// stackBaseScoped is the bottom store's scoped edge rows per (repositories,
	// files, kinds) scope (delta_writer_stack_base_scoped.go).
	stackBaseScoped    map[string]baseCacheEntry[[]ScopedEdgeRow]
	stackBaseScopedHit int
	stackBaseScopedMis int
	stackBaseScopedLen int
	// stackRecorded is the view below's recorded edges per path
	// (delta_writer_stack_recorded.go).
	stackRecorded    map[string]baseCacheEntry[[]*Edge]
	stackRecordedHit int
	stackRecordedMis int
	stackRecordedLen int
}

// NewBaseProjectionCache returns an empty standalone cache bounded to
// DefaultBaseProjectionCacheMaxBytes.
func NewBaseProjectionCache() *BaseProjectionCache {
	return NewBaseProjectionCacheWithBudget(DefaultBaseProjectionCacheMaxBytes, nil, nil)
}

// NewBaseProjectionCacheWithBudget returns an empty cache bounded by maxBytes
// locally and by an optional shared ProjectionCacheBudget. maxBytes <= 0
// disables caching.
func NewBaseProjectionCacheWithBudget(maxBytes int64, budget *ProjectionCacheBudget, onPressure func(need int64) int64) *BaseProjectionCache {
	if maxBytes <= 0 {
		return &BaseProjectionCache{budget: budget, onPressure: onPressure}
	}
	return &BaseProjectionCache{
		maxBytes:     maxBytes,
		maxEdgeBytes: maxBytes / 2,
		budget:       budget,
		onPressure:   onPressure,
	}
}

// Bytes reports the cache's currently retained estimated bytes (lock-free).
func (c *BaseProjectionCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	return c.bytesAtomic.Load()
}

// MaxBytes reports the cache's local byte ceiling (0 when disabled).
func (c *BaseProjectionCache) MaxBytes() int64 {
	if c == nil {
		return 0
	}
	return c.maxBytes
}

// Detached reports whether Detach has permanently retired this cache.
func (c *BaseProjectionCache) Detached() bool {
	if c == nil {
		return true
	}
	return c.detachedAtomic.Load()
}

// IntraEvictions returns the total number of intra-stack entry evictions
// performed by this cache (monotonic across Detach).
func (c *BaseProjectionCache) IntraEvictions() int64 {
	if c == nil {
		return 0
	}
	return c.intraEvictions.Load()
}

// Detach retires the cache permanently, clears all 15 internal maps, and
// releases its reserved bytes back to the shared budget.
func (c *BaseProjectionCache) Detach() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	c.detached = true
	c.detachedAtomic.Store(true)
	c.edgeLRU = baseCacheLRUList{}
	c.nonEdgeLRU = baseCacheLRUList{}
	c.evictableEdgeBytes = 0
	c.evictableNonEdgeBytes = 0
	c.imports = nil
	c.fileIDs = nil
	c.stackImports = nil
	c.stackFileIDs = nil
	c.stackNodes = nil
	c.stackNameRows = nil
	c.stackFacts = nil
	c.stackPlaces = nil
	c.stackRepos = nil
	c.stackReposRead = false
	c.stackPathNodes = nil
	c.stackLayerAdj = nil
	c.stackBaseAdj = [2]map[string]baseCacheEntry[[]*Edge]{}
	c.stackBaseAdjLen = 0
	c.stackBaseScoped = nil
	c.stackBaseScopedLen = 0
	c.stackRecorded = nil
	c.stackRecordedLen = 0
	c.stackInIDs = nil
	freed := c.curBytes
	c.curBytes = 0
	c.edgeBytes = 0
	c.bytesAtomic.Store(0)
	c.edgeBytesAtomic.Store(0)
	c.mu.Unlock()
	if c.budget != nil && freed > 0 {
		c.budget.Release(freed)
	}
	return freed
}

func (c *BaseProjectionCache) remLocalAvail(isEdge bool) int64 {
	avail := c.maxBytes - c.bytesAtomic.Load()
	if isEdge {
		if edgeAvail := c.maxEdgeBytes - c.edgeBytesAtomic.Load(); edgeAvail < avail {
			avail = edgeAvail
		}
	}
	if avail < 0 {
		return 0
	}
	return avail
}

// prepareHeadroom asks onPressure to free global budget headroom before Phase 3
// without holding c.mu. Speculative prewarm passes allowEvict=false so it never
// evicts an active stack.
func (c *BaseProjectionCache) prepareHeadroom(need int64, isEdge, atomic, allowEvict bool) {
	if !allowEvict || c.maxBytes <= 0 || c.detachedAtomic.Load() || c.budget == nil || c.onPressure == nil || need <= 0 {
		return
	}
	avail := c.remLocalAvail(isEdge)
	limit := c.budget.Limit()
	if avail <= 0 || limit <= 0 {
		return
	}
	if atomic {
		if need > avail || need > limit || c.budget.HasHeadroom(need) {
			return
		}
		c.onPressure(need)
		return
	}
	req := min(need, min(avail, limit))
	if req <= 0 || c.budget.HasHeadroom(req) {
		return
	}
	c.onPressure(req)
}

// tryAdmitLocked checks local and shared byte ceilings under c.mu, evicting
// older-batch intra-stack LRU entries when batch.allowEvict is true, and
// reserves n bytes atomically on success.
func (c *BaseProjectionCache) tryAdmitLocked(n int64, isEdge bool, batch *baseCacheAdmitBatch) bool {
	if c.detached || c.maxBytes <= 0 || n < 0 {
		return false
	}
	if n > c.maxBytes || (isEdge && n > c.maxEdgeBytes) {
		return false
	}
	if c.budget != nil {
		lim := c.budget.Limit()
		if lim <= 0 || n > lim {
			return false
		}
	}

	// Fast path: fits locally and in shared budget without eviction.
	fitsLocal := c.curBytes-(c.maxBytes-n) <= 0 && (!isEdge || c.edgeBytes-(c.maxEdgeBytes-n) <= 0)
	if fitsLocal && (c.budget == nil || c.budget.TryReserve(n)) {
		c.curBytes += n
		c.bytesAtomic.Store(c.curBytes)
		if isEdge {
			c.edgeBytes += n
			c.edgeBytesAtomic.Store(c.edgeBytes)
		}
		return true
	}

	// Speculative / non-evicting callers never evict intra-stack entries.
	if batch == nil || !batch.allowEvict {
		return false
	}

	// Pre-eviction achievability guard: never wipe healthy entries for an item
	// that cannot fit under local ceilings, pinned bytes, or lowered SetLimit overshoot.
	if !c.canReachBytesLocked(n, isEdge, batch) {
		return false
	}

	var freed int64

	// Phase A: satisfy maxEdgeBytes when admitting an edge entry.
	for isEdge && c.edgeBytes-(c.maxEdgeBytes-n) > 0 {
		f, ok := c.popEdgeHeadLocked(batch)
		if !ok {
			break
		}
		freed += f
	}

	// Phase B: satisfy maxBytes — always prefer nonEdgeLRU first, fallback to
	// edgeLRU. Phase A already enforces edgeBytes <= maxEdgeBytes, so reaching
	// Phase B with isEdge==true means non-edge + pinned borrowed into edge's
	// half; preferring nonEdgeLRU lets edges reclaim up to their 50% share.
	for c.curBytes-(c.maxBytes-n) > 0 {
		f, ok := c.popNextEvictableLocked(false, batch)
		if !ok {
			break
		}
		freed += f
	}

	// Release local evictions back to shared budget & verify local ceilings.
	if c.budget != nil && freed > 0 {
		c.budget.Release(freed)
	}
	if c.curBytes-(c.maxBytes-n) > 0 || (isEdge && c.edgeBytes-(c.maxEdgeBytes-n) > 0) {
		return false
	}

	// Phase C: satisfy global c.budget.TryReserve(n) when global budget is still
	// full despite prepareHeadroom.
	reserved := c.budget == nil
	if !reserved && c.budget.TryReserve(n) {
		reserved = true
	}
	for step := 0; step < 8 && !reserved; step++ {
		lim := c.budget.Limit()
		if lim <= 0 || n > lim {
			return false
		}
		globalNeed := c.budget.Used() - (lim - n)
		if globalNeed <= 0 {
			if c.budget.TryReserve(n) {
				reserved = true
				break
			}
			continue
		}
		remEvict := max(int64(0), c.evictableEdgeBytes-batch.edgeBytes) +
			max(int64(0), c.evictableNonEdgeBytes-batch.nonEdgeBytes)
		if globalNeed > remEvict {
			return false
		}
		preferEdge := isEdge && (c.curBytes-c.edgeBytes <= c.maxBytes-c.maxEdgeBytes)
		var stepFreed int64
		for stepFreed < globalNeed {
			f, ok := c.popNextEvictableLocked(preferEdge, batch)
			if !ok {
				break
			}
			stepFreed += f
		}
		if stepFreed == 0 {
			return false
		}
		c.budget.Release(stepFreed)
		if c.budget.TryReserve(n) {
			reserved = true
			break
		}
	}
	if !reserved {
		return false
	}

	c.curBytes += n
	c.bytesAtomic.Store(c.curBytes)
	if isEdge {
		c.edgeBytes += n
		c.edgeBytesAtomic.Store(c.edgeBytes)
	}
	return true
}

// Stats reports the directory-index and import-adjacency hits and misses so
// far.
func (c *BaseProjectionCache) Stats() (fileHits, fileMisses, importHits, importMisses int) {
	if c == nil {
		return 0, 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.importHit, c.importMis
}

// importAdjacency answers paths from the cache, loading the missing ones in
// one call. complete=false from the load is passed through and caches nothing.
func (c *BaseProjectionCache) importAdjacency(paths []string, allowEvict bool, load func([]string) (map[string][]string, bool)) (map[string][]string, bool) {
	out := make(map[string][]string, len(paths))
	seen := make(map[string]struct{}, len(paths))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			missing = append(missing, p)
		}
		c.importMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			if entry, ok := c.imports[p]; ok {
				c.touchLRULocked(entry.lru, false)
				if len(entry.val) > 0 {
					out[p] = entry.val
				}
				c.importHit++
				continue
			}
			missing = append(missing, p)
		}
		c.importMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out, true
	}
	loaded, complete := load(missing)
	if !complete {
		return nil, false
	}
	vals := make([][]string, len(missing))
	for i, p := range missing {
		targets := append([]string(nil), loaded[p]...)
		vals[i] = targets
		if len(targets) > 0 {
			out[p] = targets
		}
	}
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out, true
	}
	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(false)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, p := range missing {
		cost := EstimateMapEntryBytes(len(p)) + EstimateStringSliceBytes(vals[i])
		costs[i] = cost
		if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, false, false, allowEvict)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out, true
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	for i, p := range missing {
		if c.imports != nil {
			if _, exists := c.imports[p]; exists {
				continue
			}
		}
		if !c.tryAdmitLocked(costs[i], false, &batch) {
			continue
		}
		if c.imports == nil {
			c.imports = make(map[string]baseCacheEntry[[]string])
		}
		elem := &baseCacheLRUElem{key: p, bytes: costs[i], kind: cacheKindImports}
		c.imports[p] = baseCacheEntry[[]string]{val: vals[i], lru: elem}
		c.linkLRULocked(elem, false, &batch)
	}
	c.mu.Unlock()
	return out, true
}

// fileIdentities answers one repository set from the cache or loads it.
func (c *BaseProjectionCache) fileIdentities(repos []string, allowEvict bool, load func() []FileNodeIdentity) []FileNodeIdentity {
	key := append([]string(nil), repos...)
	sort.Strings(key)
	k := strings.Join(key, "\x00")
	c.mu.Lock()
	if !c.detached && c.maxBytes > 0 {
		if rows, ok := c.fileIDs[k]; ok {
			c.hits++
			c.mu.Unlock()
			return rows
		}
	}
	c.misses++
	c.mu.Unlock()
	rows := load()
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return rows
	}
	cost := EstimateMapEntryBytes(len(k)) + EstimateFileNodeIdentitiesBytes(rows)
	c.prepareHeadroom(cost, false, true, allowEvict)
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return rows
	}
	if c.fileIDs != nil {
		if _, exists := c.fileIDs[k]; exists {
			c.mu.Unlock()
			return rows
		}
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	if c.tryAdmitLocked(cost, false, &batch) {
		if c.fileIDs == nil {
			c.fileIDs = make(map[string][]FileNodeIdentity)
		}
		c.fileIDs[k] = rows
	}
	c.mu.Unlock()
	return rows
}

// SetBaseProjectionCache installs the cache of the delta's bottom store. The
// caller guarantees the bottom store is immutable for as long as the cache
// is shared (one cache per immutable generation stack).
func (dw *DeltaWriter) SetBaseProjectionCache(c *BaseProjectionCache) { dw.baseCache = c }

// BaseProjectionCache returns the currently installed BaseProjectionCache (or nil).
func (dw *DeltaWriter) BaseProjectionCache() *BaseProjectionCache { return dw.baseCache }

// SetSpeculativeCacheFill marks whether cache writes from this DeltaWriter are
// speculative prewarm fills that must not trigger eviction of active stacks.
func (dw *DeltaWriter) SetSpeculativeCacheFill(v bool) { dw.speculativeCacheFill = v }

// stackImportEntry is one path's import targets as the stack below a delta
// composes them. filtered marks targets the bottom store answered and the
// layers' identity check filtered (the delta's own layer must filter them
// too); otherwise they are the composition's rows as read.
type stackImportEntry struct {
	targets  []string
	filtered bool
}

// stackImportAdjacency answers paths from the stack-level cache, loading the
// missing ones in one call. complete=false from the load caches nothing.
func (c *BaseProjectionCache) stackImportAdjacency(paths []string, allowEvict bool, load func([]string) (map[string]stackImportEntry, bool)) (map[string]stackImportEntry, bool) {
	out := make(map[string]stackImportEntry, len(paths))
	seen := make(map[string]struct{}, len(paths))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			missing = append(missing, p)
		}
		c.stackImportMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			if entry, ok := c.stackImports[p]; ok {
				c.touchLRULocked(entry.lru, false)
				out[p] = entry.val
				c.stackImportHit++
				continue
			}
			missing = append(missing, p)
		}
		c.stackImportMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out, true
	}
	loaded, complete := load(missing)
	if !complete {
		return nil, false
	}
	vals := make([]stackImportEntry, len(missing))
	for i, p := range missing {
		entry := loaded[p]
		entry.targets = append([]string(nil), entry.targets...)
		vals[i] = entry
		out[p] = entry
	}
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out, true
	}
	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(false)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, p := range missing {
		cost := EstimateMapEntryBytes(len(p)) + 32 + EstimateStringSliceBytes(vals[i].targets)
		costs[i] = cost
		if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, false, false, allowEvict)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out, true
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	for i, p := range missing {
		if c.stackImports != nil {
			if _, exists := c.stackImports[p]; exists {
				continue
			}
		}
		if !c.tryAdmitLocked(costs[i], false, &batch) {
			continue
		}
		if c.stackImports == nil {
			c.stackImports = make(map[string]baseCacheEntry[stackImportEntry])
		}
		elem := &baseCacheLRUElem{key: p, bytes: costs[i], kind: cacheKindStackImports}
		c.stackImports[p] = baseCacheEntry[stackImportEntry]{val: vals[i], lru: elem}
		c.linkLRULocked(elem, false, &batch)
	}
	c.mu.Unlock()
	return out, true
}

// StackStats reports the stack-level import-adjacency hits and misses.
func (c *BaseProjectionCache) StackStats() (importHits, importMisses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackImportHit, c.stackImportMis
}

// stackFileIdentities answers one repository set's file identities as the
// layers below a delta compose them over the bottom store, or loads them.
func (c *BaseProjectionCache) stackFileIdentities(repos []string, allowEvict bool, load func() []FileNodeIdentity) []FileNodeIdentity {
	key := append([]string(nil), repos...)
	sort.Strings(key)
	k := strings.Join(key, "\x00")
	c.mu.Lock()
	if !c.detached && c.maxBytes > 0 {
		if rows, ok := c.stackFileIDs[k]; ok {
			c.stackFileHit++
			c.mu.Unlock()
			return rows
		}
	}
	c.stackFileMis++
	c.mu.Unlock()
	rows := load()
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return rows
	}
	cost := EstimateMapEntryBytes(len(k)) + EstimateFileNodeIdentitiesBytes(rows)
	c.prepareHeadroom(cost, false, true, allowEvict)
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return rows
	}
	if c.stackFileIDs != nil {
		if _, exists := c.stackFileIDs[k]; exists {
			c.mu.Unlock()
			return rows
		}
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	if c.tryAdmitLocked(cost, false, &batch) {
		if c.stackFileIDs == nil {
			c.stackFileIDs = make(map[string][]FileNodeIdentity)
		}
		c.stackFileIDs[k] = rows
	}
	c.mu.Unlock()
	return rows
}

// StackFileStats reports the stack-level directory-index hits and misses.
func (c *BaseProjectionCache) StackFileStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackFileHit, c.stackFileMis
}

// stackFileNodes answers files' nodes of one kind set as the layers below a
// delta compose them, loading the missing files in one call.
// A file the load leaves out of its answer is not kept, and is returned in
// uncached for the caller to read itself.
func (c *BaseProjectionCache) stackFileNodes(files []string, kindKey string, allowEvict bool, load func([]string) map[string][]*Node) (out map[string][]*Node, uncached []string) {
	out = make(map[string][]*Node, len(files))
	seen := make(map[string]struct{}, len(files))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		for _, f := range files {
			if _, dup := seen[f]; dup {
				continue
			}
			seen[f] = struct{}{}
			missing = append(missing, f)
		}
		c.stackNodeMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, f := range files {
			if _, dup := seen[f]; dup {
				continue
			}
			seen[f] = struct{}{}
			if entry, ok := c.stackNodes[f+"\x00"+kindKey]; ok {
				c.touchLRULocked(entry.lru, false)
				out[f] = entry.val
				c.stackNodeHit++
				continue
			}
			missing = append(missing, f)
		}
		c.stackNodeMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out, nil
	}
	loaded := load(missing)
	type preparedNodes struct {
		ok    bool
		key   string
		nodes []*Node
		cost  int64
	}
	prepared := make([]preparedNodes, len(missing))
	for i, f := range missing {
		raw, ok := loaded[f]
		if !ok {
			uncached = append(uncached, f)
			continue
		}
		nodes := make([]*Node, 0, len(raw))
		for _, n := range raw {
			nodes = append(nodes, cloneDeltaNode(n))
		}
		out[f] = nodes
		prepared[i] = preparedNodes{ok: true, key: f + "\x00" + kindKey, nodes: nodes}
	}
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out, uncached
	}
	remAvail := c.remLocalAvail(false)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i := range prepared {
		if !prepared[i].ok {
			continue
		}
		cost := EstimateMapEntryBytes(len(prepared[i].key)) + EstimateNodesBytes(prepared[i].nodes)
		prepared[i].cost = cost
		if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, false, false, allowEvict)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out, uncached
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	for i := range prepared {
		if !prepared[i].ok {
			continue
		}
		if c.stackNodes != nil {
			if _, exists := c.stackNodes[prepared[i].key]; exists {
				continue
			}
		}
		if !c.tryAdmitLocked(prepared[i].cost, false, &batch) {
			continue
		}
		if c.stackNodes == nil {
			c.stackNodes = make(map[string]baseCacheEntry[[]*Node])
		}
		elem := &baseCacheLRUElem{key: prepared[i].key, bytes: prepared[i].cost, kind: cacheKindStackNodes}
		c.stackNodes[prepared[i].key] = baseCacheEntry[[]*Node]{val: prepared[i].nodes, lru: elem}
		c.linkLRULocked(elem, false, &batch)
	}
	c.mu.Unlock()
	return out, uncached
}

// StackNodeStats reports the stack-level per-file node hits and misses.
func (c *BaseProjectionCache) StackNodeStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackNodeHit, c.stackNodeMis
}

// stackNames is stackNamesChecked for a load that cannot fail.
func (c *BaseProjectionCache) stackNames(scopeKey string, names []string, allowEvict bool, load func([]string) map[string][]*Node) map[string][]*Node {
	out, _ := c.stackNamesChecked(scopeKey, names, allowEvict, func(missing []string) (map[string][]*Node, error) {
		return load(missing), nil
	})
	return out
}

// stackNamesChecked answers names in one repository/language scope as the
// layers below a delta compose them, loading the missing names in one call.
// An absent name is kept as known-absent, so a load that fails keeps nothing:
// its error is returned with the names answered so far, and the next read
// loads them again.
func (c *BaseProjectionCache) stackNamesChecked(scopeKey string, names []string, allowEvict bool, load func([]string) (map[string][]*Node, error)) (map[string][]*Node, error) {
	out := make(map[string][]*Node, len(names))
	seen := make(map[string]struct{}, len(names))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		for _, name := range names {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			missing = append(missing, name)
		}
		c.stackNameMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, name := range names {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			if entry, ok := c.stackNameRows[scopeKey+"\x00"+name]; ok {
				c.touchLRULocked(entry.lru, false)
				out[name] = entry.val
				c.stackNameHit++
				continue
			}
			missing = append(missing, name)
		}
		c.stackNameMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out, nil
	}
	loaded, err := load(missing)
	if err != nil {
		return out, err
	}
	vals := make([][]*Node, len(missing))
	for i, name := range missing {
		rows := loaded[name]
		vals[i] = rows
		out[name] = rows
	}
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out, nil
	}
	keys := make([]string, len(missing))
	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(false)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, name := range missing {
		k := scopeKey + "\x00" + name
		keys[i] = k
		cost := EstimateMapEntryBytes(len(k)) + EstimateNodesBytes(vals[i])
		costs[i] = cost
		if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, false, false, allowEvict)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out, nil
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	for i := range missing {
		k := keys[i]
		if c.stackNameRows != nil {
			if _, exists := c.stackNameRows[k]; exists {
				continue
			}
		}
		if !c.tryAdmitLocked(costs[i], false, &batch) {
			continue
		}
		if c.stackNameRows == nil {
			c.stackNameRows = make(map[string]baseCacheEntry[[]*Node])
		}
		elem := &baseCacheLRUElem{key: k, bytes: costs[i], kind: cacheKindStackNameRows}
		c.stackNameRows[k] = baseCacheEntry[[]*Node]{val: vals[i], lru: elem}
		c.linkLRULocked(elem, false, &batch)
	}
	c.mu.Unlock()
	return out, nil
}

// StackNameStats reports the stack-level name hits and misses.
func (c *BaseProjectionCache) StackNameStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackNameHit, c.stackNameMis
}

// stackRefFactsByTargets answers the stack's reference facts into targets,
// per target, loading the missing targets in one call. An error caches
// nothing.
func (c *BaseProjectionCache) stackRefFactsByTargets(repo string, targets []string, allowEvict bool, load func(string, []string) (map[string][]RefFact, error)) (map[string][]RefFact, error) {
	byTarget := make(map[string][]RefFact, len(targets))
	seen := make(map[string]struct{}, len(targets))
	uniqTargets := make([]string, 0, len(targets))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		for _, id := range targets {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			uniqTargets = append(uniqTargets, id)
			missing = append(missing, id)
		}
		c.stackFactMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, id := range targets {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			uniqTargets = append(uniqTargets, id)
			if entry, ok := c.stackFacts[repo+"\x00"+id]; ok {
				c.touchLRULocked(entry.lru, false)
				byTarget[id] = entry.val
				c.stackFactHit++
				continue
			}
			missing = append(missing, id)
		}
		c.stackFactMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) > 0 {
		loaded, err := load(repo, missing)
		if err != nil {
			return nil, err
		}
		fresh := make(map[string][]RefFact, len(missing))
		for _, facts := range loaded {
			for _, fact := range facts {
				fresh[fact.ToID] = append(fresh[fact.ToID], fact)
			}
		}
		for _, id := range missing {
			byTarget[id] = fresh[id]
		}
		if !c.detachedAtomic.Load() && c.maxBytes > 0 {
			keys := make([]string, len(missing))
			costs := make([]int64, len(missing))
			remAvail := c.remLocalAvail(false)
			var budgetLimit int64
			if c.budget != nil {
				budgetLimit = c.budget.Limit()
			}
			var admittableCost int64
			for i, id := range missing {
				k := repo + "\x00" + id
				keys[i] = k
				cost := EstimateMapEntryBytes(len(k)) + EstimateRefFactsBytes(fresh[id])
				costs[i] = cost
				if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
					admittableCost += cost
					remAvail -= cost
				}
			}
			if admittableCost > 0 {
				c.prepareHeadroom(admittableCost, false, false, allowEvict)
			}
			c.mu.Lock()
			if !c.detached && c.maxBytes > 0 {
				batch := c.beginAdmitBatchLocked(allowEvict)
				for i, id := range missing {
					k := keys[i]
					if c.stackFacts != nil {
						if _, exists := c.stackFacts[k]; exists {
							continue
						}
					}
					if !c.tryAdmitLocked(costs[i], false, &batch) {
						continue
					}
					if c.stackFacts == nil {
						c.stackFacts = make(map[string]baseCacheEntry[[]RefFact])
					}
					elem := &baseCacheLRUElem{key: k, bytes: costs[i], kind: cacheKindStackFacts}
					c.stackFacts[k] = baseCacheEntry[[]RefFact]{val: fresh[id], lru: elem}
					c.linkLRULocked(elem, false, &batch)
				}
			}
			c.mu.Unlock()
		}
	}
	out := make(map[string][]RefFact)
	for _, id := range uniqTargets {
		for _, fact := range byTarget[id] {
			out[fact.FilePath] = append(out[fact.FilePath], fact)
		}
	}
	return out, nil
}

// StackRefFactStats reports the stack-level reference-fact hits and misses.
func (c *BaseProjectionCache) StackRefFactStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackFactHit, c.stackFactMis
}

// stackPlacements answers identities' placements as the layers below a delta
// compose them, loading the missing ones in one call. An absent identity is
// kept as known-absent.
func (c *BaseProjectionCache) stackPlacements(ids []string, allowEvict bool, load func([]string) map[string]NodePlacement) map[string]NodePlacement {
	out := make(map[string]NodePlacement, len(ids))
	seen := make(map[string]struct{}, len(ids))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		for _, id := range ids {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			missing = append(missing, id)
		}
		c.stackPlaceMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, id := range ids {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			if entry, ok := c.stackPlaces[id]; ok {
				c.touchLRULocked(entry.lru, false)
				if entry.val != nil {
					out[id] = *entry.val
				}
				c.stackPlaceHit++
				continue
			}
			missing = append(missing, id)
		}
		c.stackPlaceMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out
	}
	loaded := load(missing)
	vals := make([]*NodePlacement, len(missing))
	for i, id := range missing {
		if placement, ok := loaded[id]; ok {
			kept := placement
			vals[i] = &kept
			out[id] = placement
		}
	}
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out
	}
	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(false)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, id := range missing {
		cost := EstimateMapEntryBytes(len(id)) + EstimateNodePlacementBytes(vals[i])
		costs[i] = cost
		if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, false, false, allowEvict)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	for i, id := range missing {
		if c.stackPlaces != nil {
			if _, exists := c.stackPlaces[id]; exists {
				continue
			}
		}
		if !c.tryAdmitLocked(costs[i], false, &batch) {
			continue
		}
		if c.stackPlaces == nil {
			c.stackPlaces = make(map[string]baseCacheEntry[*NodePlacement])
		}
		elem := &baseCacheLRUElem{key: id, bytes: costs[i], kind: cacheKindStackPlaces}
		c.stackPlaces[id] = baseCacheEntry[*NodePlacement]{val: vals[i], lru: elem}
		c.linkLRULocked(elem, false, &batch)
	}
	c.mu.Unlock()
	return out
}

// StackPlacementStats reports the stack-level placement hits and misses.
func (c *BaseProjectionCache) StackPlacementStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackPlaceHit, c.stackPlaceMis
}

// stackRepoPrefixes answers the stack's repository listing, reading it once.
func (c *BaseProjectionCache) stackRepoPrefixes(allowEvict bool, load func() []string) []string {
	c.mu.Lock()
	if !c.detached && c.maxBytes > 0 && c.stackReposRead {
		repos := c.stackRepos
		c.mu.Unlock()
		return repos
	}
	c.mu.Unlock()
	repos := load()
	sort.Strings(repos)
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return repos
	}
	cost := EstimateMapEntryBytes(0) + EstimateStringSliceBytes(repos)
	c.prepareHeadroom(cost, false, true, allowEvict)
	c.mu.Lock()
	if !c.detached && c.maxBytes > 0 && !c.stackReposRead {
		batch := c.beginAdmitBatchLocked(allowEvict)
		if c.tryAdmitLocked(cost, false, &batch) {
			c.stackRepos, c.stackReposRead = repos, true
		}
	}
	c.mu.Unlock()
	return repos
}

// peekFileNodesByPath reads already-cached path node entries without inserting
// misses or allocating c.stackPathNodes when nil/detached.
func (c *BaseProjectionCache) peekFileNodesByPath(paths []string) (hits map[string][]*Node, missing []string) {
	if len(paths) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(paths))
	if c == nil {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			missing = append(missing, p)
		}
		return nil, missing
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.detached || c.maxBytes <= 0 || c.stackPathNodes == nil {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			missing = append(missing, p)
		}
		return nil, missing
	}
	for _, p := range paths {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		if entry, ok := c.stackPathNodes[p]; ok {
			c.touchLRULocked(entry.lru, false)
			if hits == nil {
				hits = make(map[string][]*Node)
			}
			hits[p] = entry.val
			c.stackPathHit++
			continue
		}
		missing = append(missing, p)
	}
	return hits, missing
}

// stackFileNodesByPath answers the stack's per-path file nodes below the delta
// from the cache or loads the missing paths (a path with no nodes is kept
// empty).
func (c *BaseProjectionCache) stackFileNodesByPath(paths []string, allowEvict bool, load func([]string) map[string][]*Node) map[string][]*Node {
	out := make(map[string][]*Node, len(paths))
	seen := make(map[string]struct{}, len(paths))
	var missing []string
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			missing = append(missing, p)
		}
		c.stackPathMis += len(missing)
		c.mu.Unlock()
	} else {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			if entry, ok := c.stackPathNodes[p]; ok {
				c.touchLRULocked(entry.lru, false)
				out[p] = entry.val
				c.stackPathHit++
				continue
			}
			missing = append(missing, p)
		}
		c.stackPathMis += len(missing)
		c.mu.Unlock()
	}
	if len(missing) == 0 {
		return out
	}
	loaded := load(missing)
	vals := make([][]*Node, len(missing))
	for i, p := range missing {
		nodes := loaded[p]
		if nodes == nil {
			nodes = []*Node{}
		}
		vals[i] = nodes
		out[p] = nodes
	}
	if c.detachedAtomic.Load() || c.maxBytes <= 0 {
		return out
	}
	costs := make([]int64, len(missing))
	remAvail := c.remLocalAvail(false)
	var budgetLimit int64
	if c.budget != nil {
		budgetLimit = c.budget.Limit()
	}
	var admittableCost int64
	for i, p := range missing {
		cost := EstimateMapEntryBytes(len(p)) + EstimateNodesBytes(vals[i])
		costs[i] = cost
		if cost <= remAvail && (c.budget == nil || cost <= budgetLimit) {
			admittableCost += cost
			remAvail -= cost
		}
	}
	if admittableCost > 0 {
		c.prepareHeadroom(admittableCost, false, false, allowEvict)
	}
	c.mu.Lock()
	if c.detached || c.maxBytes <= 0 {
		c.mu.Unlock()
		return out
	}
	batch := c.beginAdmitBatchLocked(allowEvict)
	for i, p := range missing {
		if c.stackPathNodes != nil {
			if _, exists := c.stackPathNodes[p]; exists {
				continue
			}
		}
		if !c.tryAdmitLocked(costs[i], false, &batch) {
			continue
		}
		if c.stackPathNodes == nil {
			c.stackPathNodes = make(map[string]baseCacheEntry[[]*Node])
		}
		elem := &baseCacheLRUElem{key: p, bytes: costs[i], kind: cacheKindStackPathNodes}
		c.stackPathNodes[p] = baseCacheEntry[[]*Node]{val: vals[i], lru: elem}
		c.linkLRULocked(elem, false, &batch)
	}
	c.mu.Unlock()
	return out
}

// StackFileNodeStats reports the stack-level per-path file-node hits and
// misses.
func (c *BaseProjectionCache) StackFileNodeStats() (hits, misses int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stackPathHit, c.stackPathMis
}
