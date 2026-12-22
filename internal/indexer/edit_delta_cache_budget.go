package indexer

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const editDeltaCacheDefaultMaxBytes int64 = 512 << 20

// Secondary count ceilings; byte budget (editDeltaBudget) is primary.
// Kept as package vars so unit tests can temporarily lower them with t.Cleanup.
var (
	editDeltaMaxStackEntries    = 32
	editDeltaMaxContractEntries = 64
)

var (
	editDeltaBudget             = graph.NewProjectionCacheBudget(resolveEditDeltaCacheMaxBytes())
	editDeltaCacheEvictions     atomic.Int64
	editDeltaCacheInvalidations atomic.Int64
)

func init() {
	store_sqlite.RegisterGenerationInvalidationObserver(handleEditDeltaGenerationInvalidation)
}

func resolveEditDeltaCacheMaxBytes() int64 {
	return parseEditDeltaCacheMaxBytes(os.Getenv("GORTEX_EDIT_DELTA_CACHE_MAX_MB"))
}

func parseEditDeltaCacheMaxBytes(raw string) int64 {
	v := strings.TrimSpace(raw)
	if v == "" {
		return editDeltaCacheDefaultMaxBytes
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			if n > 0 {
				return math.MaxInt64
			}
			return 0
		}
		return editDeltaCacheDefaultMaxBytes
	}
	if n <= 0 {
		return 0
	}
	if n > math.MaxInt64>>20 {
		return math.MaxInt64
	}
	return n << 20
}

func perStackMaxBytes(limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	return max(int64(1), limit/2)
}

func prewarmReserveBytes(limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	return perStackMaxBytes(limit) / 8
}

// EditDeltaCacheStatsSnapshot reports process-wide edit-delta cache usage.
type EditDeltaCacheStatsSnapshot struct {
	UsedBytes      int64
	LimitBytes     int64
	Stacks         int
	Evictions      int64
	IntraEvictions int64
	Invalidations  int64
}

// EditDeltaCacheStats returns a point-in-time snapshot of edit-delta stack
// cache memory usage and lifecycle counters.
func EditDeltaCacheStats() EditDeltaCacheStatsSnapshot {
	editDeltaStackReg.mu.Lock()
	stacks := len(editDeltaStackReg.byKey)
	editDeltaStackReg.mu.Unlock()
	return EditDeltaCacheStatsSnapshot{
		UsedBytes:      editDeltaBudget.Used(),
		LimitBytes:     editDeltaBudget.Limit(),
		Stacks:         stacks,
		Evictions:      editDeltaCacheEvictions.Load(),
		IntraEvictions: editDeltaBudget.IntraEvictions(),
		Invalidations:  editDeltaCacheInvalidations.Load(),
	}
}

func setEditDeltaCacheMaxBytesForTest(n int64) (restore func()) {
	prev := editDeltaBudget.Limit()
	editDeltaBudget.SetLimit(0)
	resetAllEditDeltaStackCaches()
	if n < 0 {
		n = 0
	}
	editDeltaBudget.SetLimit(n)
	return func() {
		editDeltaBudget.SetLimit(0)
		resetAllEditDeltaStackCaches()
		editDeltaBudget.SetLimit(prev)
	}
}

// editDeltaStoreIdentity returns the shared store core token when store
// exposes one, or store itself (preserving synthetic test keys).
func editDeltaStoreIdentity(store any) any {
	if store == nil {
		return nil
	}
	if withCore, ok := store.(interface{ CoreIdentity() any }); ok {
		if core := withCore.CoreIdentity(); core != nil {
			return core
		}
	}
	return store
}

type editDeltaGenEpoch struct {
	gen   int64
	epoch uint64
}

type editDeltaKeyMeta struct {
	storeToken string
	gens       []editDeltaGenEpoch
	ok         bool
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseEditDeltaKeyMeta parses canonical 5+-part keys produced by
// editDeltaContractCacheKey / editDeltaBaseCacheKey / editDeltaRegistryKey.
// Decorated or synthetic keys return ok=false.
func parseEditDeltaKeyMeta(key string) editDeltaKeyMeta {
	parts := strings.Split(key, "\x00")
	if len(parts) < 5 || parts[0] == "" {
		return editDeltaKeyMeta{}
	}
	gens := make([]editDeltaGenEpoch, 0, len(parts)-4)
	for _, tok := range parts[4:] {
		if tok == "" {
			return editDeltaKeyMeta{}
		}
		genStr, epochStr, hasDot := strings.Cut(tok, ".")
		if !isAllASCIIDigits(genStr) {
			return editDeltaKeyMeta{}
		}
		gen, err := strconv.ParseInt(genStr, 10, 64)
		if err != nil || gen <= 0 {
			return editDeltaKeyMeta{}
		}
		var epoch uint64
		if hasDot {
			if !isAllASCIIDigits(epochStr) {
				return editDeltaKeyMeta{}
			}
			ep, err := strconv.ParseUint(epochStr, 10, 64)
			if err != nil || ep == 0 {
				return editDeltaKeyMeta{}
			}
			epoch = ep
		}
		gens = append(gens, editDeltaGenEpoch{gen: gen, epoch: epoch})
	}
	return editDeltaKeyMeta{storeToken: parts[0], gens: gens, ok: true}
}

// editDeltaBaseKeyFromScopeKey converts a canonical 5+-part scoped key
// (<store>\x00<repo>\x00<ws>\x00<proj>\x00<gens...>) to its base-cache key
// (<store>\x00*\x00\x00\x00<gens...>), or "" if malformed.
func editDeltaBaseKeyFromScopeKey(scopeKey string) string {
	if !parseEditDeltaKeyMeta(scopeKey).ok {
		return ""
	}
	parts := strings.Split(scopeKey, "\x00")
	var b strings.Builder
	b.WriteString(parts[0])
	b.WriteString("\x00*\x00\x00")
	for _, p := range parts[4:] {
		b.WriteByte(0)
		b.WriteString(p)
	}
	return b.String()
}

func metaMatchesInvalidation(meta editDeltaKeyMeta, ev store_sqlite.GenerationInvalidation) bool {
	if !meta.ok || ev.StoreCore == nil {
		return false
	}
	if meta.storeToken != fmt.Sprintf("%p", ev.StoreCore) {
		return false
	}
	switch ev.Kind {
	case store_sqlite.GenerationInvalidationStoreClosed:
		return true
	case store_sqlite.GenerationInvalidationRetired:
		for _, g := range meta.gens {
			if g.gen == ev.GenerationID {
				return true
			}
		}
	case store_sqlite.GenerationInvalidationEpochAdvanced:
		for _, g := range meta.gens {
			if g.gen == ev.GenerationID && g.epoch < ev.NewEpoch {
				return true
			}
		}
	}
	return false
}

type paramIndexEntry struct {
	table map[int]string
	bytes int64
}

type depCacheEntry struct {
	rows  []graph.RepoNodeIdentity
	bytes int64
}

type editDeltaStackEntry struct {
	key           string
	meta          editDeltaKeyMeta
	base          *graph.BaseProjectionCache
	priorViews    map[string]priorAdjacency
	priorBytes    int64
	priorLRUHead  *priorViewLRUElem
	priorLRUTail  *priorViewLRUElem
	priorBatchGen uint64
	belowRows     map[string]editDeltaPathRows
	belowBytes    int64
	provides      providesStack
	hasProvides   bool
	providesBytes int64
	paramIndex    map[string]paramIndexEntry
	paramBytes    int64
	deps          map[string]depCacheEntry
	depsBytes     int64
}

func (e *editDeltaStackEntry) clearPriorViewsLocked() {
	e.priorViews = nil
	e.priorBytes = 0
	e.priorLRUHead = nil
	e.priorLRUTail = nil
}

func (e *editDeltaStackEntry) pushPriorLRULocked(elem *priorViewLRUElem) {
	if elem == nil {
		return
	}
	elem.prev = e.priorLRUTail
	elem.next = nil
	if e.priorLRUTail != nil {
		e.priorLRUTail.next = elem
	} else {
		e.priorLRUHead = elem
	}
	e.priorLRUTail = elem
}

func (e *editDeltaStackEntry) touchPriorLRULocked(elem *priorViewLRUElem) {
	if elem == nil || e.priorLRUTail == elem {
		return
	}
	if elem.prev != nil {
		elem.prev.next = elem.next
	} else if e.priorLRUHead == elem {
		e.priorLRUHead = elem.next
	}
	if elem.next != nil {
		elem.next.prev = elem.prev
	} else if e.priorLRUTail == elem {
		e.priorLRUTail = elem.prev
	}
	elem.prev = nil
	elem.next = nil
	e.pushPriorLRULocked(elem)
}

func (e *editDeltaStackEntry) popOldestPriorLocked(curGen uint64) (int64, bool) {
	head := e.priorLRUHead
	if head == nil || head.gen >= curGen {
		return 0, false
	}
	e.priorLRUHead = head.next
	if e.priorLRUHead != nil {
		e.priorLRUHead.prev = nil
	} else {
		e.priorLRUTail = nil
	}
	head.prev = nil
	head.next = nil
	delete(e.priorViews, head.id)
	e.priorBytes = max(int64(0), e.priorBytes-head.bytes)
	editDeltaBudget.RecordIntraEviction()
	return head.bytes, true
}

func (e *editDeltaStackEntry) isEmpty() bool {
	return e.base == nil &&
		len(e.priorViews) == 0 &&
		len(e.belowRows) == 0 &&
		!e.hasProvides &&
		len(e.paramIndex) == 0 &&
		len(e.deps) == 0
}

func (e *editDeltaStackEntry) indexerBytes() int64 {
	return e.priorBytes + e.belowBytes + e.providesBytes + e.paramBytes + e.depsBytes
}

func editDeltaStackBytesLocked(e *editDeltaStackEntry) int64 {
	if e == nil {
		return 0
	}
	total := e.indexerBytes()
	if e.base != nil {
		total += e.base.Bytes()
	}
	return total
}

func editDeltaStackBytes(key string) int64 {
	editDeltaStackReg.mu.Lock()
	total := editDeltaStackBytesLocked(editDeltaStackReg.byKey[key])
	editDeltaStackReg.mu.Unlock()
	return total
}

// editDeltaStackReg unifies all per-stack edit-delta caches under one leaf
// mutex with whole-stack LRU eviction. Callers MUST unlock mu before calling
// victim.base.Detach() so BaseProjectionCache.mu never nests under reg.mu.
var editDeltaStackReg struct {
	mu    sync.Mutex
	lru   []string // oldest first, most recently used last
	byKey map[string]*editDeltaStackEntry
}

func touchStackLRULocked(key string) {
	lru := editDeltaStackReg.lru
	n := len(lru)
	if n > 0 && lru[n-1] == key {
		return
	}
	for i := n - 2; i >= 0; i-- {
		if lru[i] == key {
			copy(lru[i:], lru[i+1:])
			lru[n-1] = key
			return
		}
	}
}

func removeStackKeyFromLRULocked(key string) {
	lru := editDeltaStackReg.lru
	for i, k := range lru {
		if k == key {
			copy(lru[i:], lru[i+1:])
			lru[len(lru)-1] = ""
			editDeltaStackReg.lru = lru[:len(lru)-1]
			return
		}
	}
}

func newStackBaseCache(key string, limit int64) *graph.BaseProjectionCache {
	return graph.NewBaseProjectionCacheWithBudget(
		perStackMaxBytes(limit),
		editDeltaBudget,
		func(need int64) int64 {
			return evictEditDeltaForHeadroom(key, key, need, false)
		},
	)
}

func getOrCreateStackEntryLocked(key string) (entry *editDeltaStackEntry, detached []*graph.BaseProjectionCache) {
	if editDeltaStackReg.byKey == nil {
		editDeltaStackReg.byKey = make(map[string]*editDeltaStackEntry)
	}
	if existing, ok := editDeltaStackReg.byKey[key]; ok {
		touchStackLRULocked(key)
		return existing, nil
	}
	entry = &editDeltaStackEntry{
		key:  key,
		meta: parseEditDeltaKeyMeta(key),
	}
	editDeltaStackReg.byKey[key] = entry
	editDeltaStackReg.lru = append(editDeltaStackReg.lru, key)
	for len(editDeltaStackReg.lru) > editDeltaMaxStackEntries {
		victimKey := editDeltaStackReg.lru[0]
		if victimKey == key {
			break
		}
		copy(editDeltaStackReg.lru, editDeltaStackReg.lru[1:])
		editDeltaStackReg.lru[len(editDeltaStackReg.lru)-1] = ""
		editDeltaStackReg.lru = editDeltaStackReg.lru[:len(editDeltaStackReg.lru)-1]
		if victim := editDeltaStackReg.byKey[victimKey]; victim != nil {
			delete(editDeltaStackReg.byKey, victimKey)
			if freed := victim.indexerBytes(); freed > 0 {
				editDeltaBudget.Release(freed)
			}
			if victim.base != nil {
				detached = append(detached, victim.base)
				victim.base = nil
			}
			victim.clearPriorViewsLocked()
			victim.belowRows = nil
			victim.provides = providesStack{}
			victim.hasProvides = false
			victim.paramIndex = nil
			victim.deps = nil
			victim.belowBytes, victim.providesBytes, victim.paramBytes, victim.depsBytes = 0, 0, 0, 0
			editDeltaCacheEvictions.Add(1)
		}
	}
	return entry, detached
}

// editDeltaBaseCache returns the stack's BaseProjectionCache, creating it on
// first use. Returns an unregistered disabled cache when caching is disabled
// or key is invalidated (its store closed, or a generation of it retired or
// corrected).
func editDeltaBaseCache(key string) *graph.BaseProjectionCache {
	return editDeltaBaseCacheFor(key, nil)
}

// editDeltaBaseCacheFor is editDeltaBaseCache for a key of store: an
// unregistered disabled cache, and no registry entry, once store reports
// Closed or key is recorded invalidated. The check runs under
// editDeltaStackReg.mu, which the invalidation's eviction takes after the
// store's Closed flag is set and the invalidation is recorded.
func editDeltaBaseCacheFor(key string, store any) *graph.BaseProjectionCache {
	if editDeltaBudget.Limit() <= 0 {
		return graph.NewBaseProjectionCacheWithBudget(0, editDeltaBudget, nil)
	}
	editDeltaStackReg.mu.Lock()
	limit := editDeltaBudget.Limit()
	if limit <= 0 || editDeltaInvalidatedFor(key, store) {
		editDeltaStackReg.mu.Unlock()
		return graph.NewBaseProjectionCacheWithBudget(0, editDeltaBudget, nil)
	}
	entry, detached := getOrCreateStackEntryLocked(key)
	if entry.base == nil {
		entry.base = newStackBaseCache(key, limit)
	}
	base := entry.base
	editDeltaStackReg.mu.Unlock()
	for _, b := range detached {
		b.Detach()
	}
	return base
}

// editDeltaBaseCacheForPrewarm admits a stack for speculative prewarm without
// evicting any active stack or creating shell entries when headroom is below
// reserve, the stack count cap is full, or key is invalidated.
func editDeltaBaseCacheForPrewarm(key string, store any, reserve int64) (*graph.BaseProjectionCache, bool) {
	editDeltaStackReg.mu.Lock()
	limit := editDeltaBudget.Limit()
	if limit <= 0 || editDeltaInvalidatedFor(key, store) {
		editDeltaStackReg.mu.Unlock()
		return nil, false
	}
	if entry, ok := editDeltaStackReg.byKey[key]; ok {
		if entry.base != nil {
			maxB := entry.base.MaxBytes()
			if maxB <= 0 || editDeltaBudget.Remaining() <= reserve || editDeltaStackBytesLocked(entry) >= maxB-maxB/4 {
				editDeltaStackReg.mu.Unlock()
				return nil, false
			}
			touchStackLRULocked(key)
			base := entry.base
			editDeltaStackReg.mu.Unlock()
			return base, true
		}
		maxB := perStackMaxBytes(limit)
		if maxB <= 0 || editDeltaBudget.Remaining() <= reserve || editDeltaStackBytesLocked(entry) >= maxB-maxB/4 {
			editDeltaStackReg.mu.Unlock()
			return nil, false
		}
		entry.base = newStackBaseCache(key, limit)
		touchStackLRULocked(key)
		base := entry.base
		editDeltaStackReg.mu.Unlock()
		return base, true
	}
	if editDeltaBudget.Remaining() <= reserve || len(editDeltaStackReg.lru) >= editDeltaMaxStackEntries {
		editDeltaStackReg.mu.Unlock()
		return nil, false
	}
	if editDeltaStackReg.byKey == nil {
		editDeltaStackReg.byKey = make(map[string]*editDeltaStackEntry)
	}
	base := newStackBaseCache(key, limit)
	editDeltaStackReg.byKey[key] = &editDeltaStackEntry{
		key:  key,
		meta: parseEditDeltaKeyMeta(key),
		base: base,
	}
	editDeltaStackReg.lru = append(editDeltaStackReg.lru, key)
	editDeltaStackReg.mu.Unlock()
	return base, true
}

func popOldestEditDeltaStack(keepKey, keepBaseKey string) (freed int64, evicted bool) {
	var victimBase *graph.BaseProjectionCache
	editDeltaStackReg.mu.Lock()
	for i, k := range editDeltaStackReg.lru {
		if k == keepKey || (keepBaseKey != "" && k == keepBaseKey) {
			continue
		}
		entry := editDeltaStackReg.byKey[k]
		delete(editDeltaStackReg.byKey, k)
		copy(editDeltaStackReg.lru[i:], editDeltaStackReg.lru[i+1:])
		editDeltaStackReg.lru[len(editDeltaStackReg.lru)-1] = ""
		editDeltaStackReg.lru = editDeltaStackReg.lru[:len(editDeltaStackReg.lru)-1]
		if entry != nil {
			freed = entry.indexerBytes()
			if freed > 0 {
				editDeltaBudget.Release(freed)
			}
			victimBase = entry.base
			entry.base = nil
			entry.clearPriorViewsLocked()
			entry.belowRows = nil
			entry.provides = providesStack{}
			entry.hasProvides = false
			entry.paramIndex = nil
			entry.deps = nil
			entry.belowBytes, entry.providesBytes, entry.paramBytes, entry.depsBytes = 0, 0, 0, 0
		}
		evicted = true
		editDeltaCacheEvictions.Add(1)
		break
	}
	editDeltaStackReg.mu.Unlock()
	if victimBase != nil {
		freed += victimBase.Detach()
	}
	return freed, evicted
}

func popOldestEditDeltaContract(keepKey string) (freed int64, evicted bool) {
	editDeltaContractCache.Lock()
	for i, entry := range editDeltaContractCache.entries {
		if entry.key == keepKey {
			continue
		}
		freed = entry.bytes
		copy(editDeltaContractCache.entries[i:], editDeltaContractCache.entries[i+1:])
		editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = editDeltaContractCacheEntry{}
		editDeltaContractCache.entries = editDeltaContractCache.entries[:len(editDeltaContractCache.entries)-1]
		if freed > 0 {
			editDeltaBudget.Release(freed)
		}
		editDeltaCacheEvictions.Add(1)
		evicted = true
		break
	}
	editDeltaContractCache.Unlock()
	return freed, evicted
}

func popOldestEditDeltaGoInventory(keepKey string) (freed int64, evicted bool) {
	editDeltaGoInventories.Lock()
	for i, entry := range editDeltaGoInventories.entries {
		if entry.key == keepKey {
			continue
		}
		freed = entry.bytes
		copy(editDeltaGoInventories.entries[i:], editDeltaGoInventories.entries[i+1:])
		editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = editDeltaGoInventoryEntry{}
		editDeltaGoInventories.entries = editDeltaGoInventories.entries[:len(editDeltaGoInventories.entries)-1]
		if freed > 0 {
			editDeltaBudget.Release(freed)
		}
		editDeltaCacheEvictions.Add(1)
		evicted = true
		break
	}
	editDeltaGoInventories.Unlock()
	return freed, evicted
}

// evictEditDeltaForHeadroom frees global budget headroom by evicting oldest
// entries across stack/contract/inventory caches while never self-evicting
// keepKey or keepBaseKey and never wiping caches for oversized entries.
func evictEditDeltaForHeadroom(keepKey, keepBaseKey string, need int64, preferContractEvict bool) int64 {
	limit := editDeltaBudget.Limit()
	if limit <= 0 || need <= 0 || need > limit || editDeltaBudget.HasHeadroom(need) {
		return 0
	}
	maxEvictSteps := 2*editDeltaMaxStackEntries + editDeltaMaxContractEntries + 8
	var totalFreed int64
	for step := 0; step < maxEvictSteps && !editDeltaBudget.HasHeadroom(need); step++ {
		var freed int64
		var evicted bool
		if preferContractEvict {
			freed, evicted = popOldestEditDeltaContract(keepKey)
			if !evicted {
				freed, evicted = popOldestEditDeltaStack(keepKey, keepBaseKey)
			}
			if !evicted {
				freed, evicted = popOldestEditDeltaGoInventory(keepKey)
			}
		} else {
			freed, evicted = popOldestEditDeltaStack(keepKey, keepBaseKey)
			if !evicted {
				freed, evicted = popOldestEditDeltaContract(keepKey)
			}
			if !evicted {
				freed, evicted = popOldestEditDeltaGoInventory(keepKey)
			}
		}
		totalFreed += freed
		if !evicted {
			break
		}
	}
	return totalFreed
}

func pruneEmptyStackEntriesLocked() {
	kept := editDeltaStackReg.lru[:0]
	for _, k := range editDeltaStackReg.lru {
		entry := editDeltaStackReg.byKey[k]
		if entry == nil || entry.isEmpty() {
			delete(editDeltaStackReg.byKey, k)
			continue
		}
		kept = append(kept, k)
	}
	clear(editDeltaStackReg.lru[len(kept):])
	editDeltaStackReg.lru = kept
}

// resetEditDeltaContractCache empties the contract registry cache and releases
// its accounted bytes (tests).
func resetEditDeltaContractCache() {
	editDeltaContractCache.Lock()
	var freed int64
	for _, entry := range editDeltaContractCache.entries {
		freed += entry.bytes
	}
	editDeltaContractCache.entries = nil
	editDeltaContractCache.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
}

// resetEditDeltaGoInventories empties the Go file inventory cache and releases
// its accounted bytes (tests).
func resetEditDeltaGoInventories() {
	editDeltaGoInventories.Lock()
	var freed int64
	for _, entry := range editDeltaGoInventories.entries {
		freed += entry.bytes
	}
	editDeltaGoInventories.entries = nil
	editDeltaGoInventories.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
}

// resetEditDeltaPriorViews clears prior-adjacency sub-caches across stacks and
// prunes now-empty shell entries (tests).
func resetEditDeltaPriorViews() {
	editDeltaStackReg.mu.Lock()
	var freed int64
	for _, entry := range editDeltaStackReg.byKey {
		freed += entry.priorBytes
		entry.clearPriorViewsLocked()
	}
	pruneEmptyStackEntriesLocked()
	editDeltaStackReg.mu.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
}

// resetEditDeltaProvides clears provides sub-caches across stacks and prunes
// now-empty shell entries (tests).
func resetEditDeltaProvides() {
	editDeltaStackReg.mu.Lock()
	var freed int64
	for _, entry := range editDeltaStackReg.byKey {
		freed += entry.providesBytes
		entry.provides = providesStack{}
		entry.hasProvides = false
		entry.providesBytes = 0
	}
	pruneEmptyStackEntriesLocked()
	editDeltaStackReg.mu.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
}

// resetEditDeltaDeps clears dep-contract sub-caches across stacks and prunes
// now-empty shell entries (tests).
func resetEditDeltaDeps() {
	editDeltaStackReg.mu.Lock()
	var freed int64
	for _, entry := range editDeltaStackReg.byKey {
		freed += entry.depsBytes
		entry.deps = nil
		entry.depsBytes = 0
	}
	pruneEmptyStackEntriesLocked()
	editDeltaStackReg.mu.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
}

// resetEditDeltaParamIndexes clears callee-param sub-caches across stacks and
// prunes now-empty shell entries (tests).
func resetEditDeltaParamIndexes() {
	editDeltaStackReg.mu.Lock()
	var freed int64
	for _, entry := range editDeltaStackReg.byKey {
		freed += entry.paramBytes
		entry.paramIndex = nil
		entry.paramBytes = 0
	}
	pruneEmptyStackEntriesLocked()
	editDeltaStackReg.mu.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
}

// resetEditDeltaBelowRows clears below-file-row sub-caches across stacks and
// prunes now-empty shell entries (tests).
func resetEditDeltaBelowRows() {
	editDeltaStackReg.mu.Lock()
	var freed int64
	for _, entry := range editDeltaStackReg.byKey {
		freed += entry.belowBytes
		entry.belowRows = nil
		entry.belowBytes = 0
	}
	pruneEmptyStackEntriesLocked()
	editDeltaStackReg.mu.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
}

// resetAllEditDeltaStackCaches clears every edit-delta per-stack cache,
// detaches all BaseProjectionCaches, and releases all reserved bytes.
func resetAllEditDeltaStackCaches() {
	editDeltaStackReg.mu.Lock()
	var detached []*graph.BaseProjectionCache
	var freed int64
	for _, entry := range editDeltaStackReg.byKey {
		freed += entry.indexerBytes()
		if entry.base != nil {
			detached = append(detached, entry.base)
			entry.base = nil
		}
		entry.clearPriorViewsLocked()
		entry.belowRows = nil
		entry.provides = providesStack{}
		entry.hasProvides = false
		entry.paramIndex = nil
		entry.deps = nil
		entry.belowBytes, entry.providesBytes, entry.paramBytes, entry.depsBytes = 0, 0, 0, 0
	}
	editDeltaStackReg.byKey = nil
	editDeltaStackReg.lru = nil
	editDeltaStackReg.mu.Unlock()
	if freed > 0 {
		editDeltaBudget.Release(freed)
	}
	for _, b := range detached {
		b.Detach()
	}
	resetEditDeltaContractCache()
	resetEditDeltaGoInventories()
	resetEditDeltaGoOwnershipLookups()
	resetEditDeltaPriorFingerprints()
	editDeltaPrewarmed.Clear()
	resetEditDeltaChainLayers()
	resetEditDeltaInvalidated()
}

// forgetEditDeltaStacksForGeneration routes Materializer.ForgetGeneration into
// the unified invalidation handler using the store's CoreIdentity. The
// materializer forgets a generation on any failed open, transient ones
// included, so the chain-layer keeper only forgets it (Forget) and does not
// retire it.
func forgetEditDeltaStacksForGeneration(store any, generation int64) {
	core := editDeltaStoreIdentity(store)
	if core == nil || generation <= 0 {
		return
	}
	handleEditDeltaGenerationInvalidationWith(store_sqlite.GenerationInvalidation{
		StoreCore:    core,
		GenerationID: generation,
		Kind:         store_sqlite.GenerationInvalidationRetired,
	}, false)
}

// handleEditDeltaGenerationInvalidation evicts entries matching an
// authoritative store_sqlite lifecycle event across all edit-delta caches.
// Acquires each cache's leaf lock independently and never calls back into
// store_sqlite.
func handleEditDeltaGenerationInvalidation(ev store_sqlite.GenerationInvalidation) {
	handleEditDeltaGenerationInvalidationWith(ev, true)
}

// handleEditDeltaGenerationInvalidationWith is the invalidation handler;
// authoritative says a Retired event is the store's terminal retirement
// (the chain-layer keeper then refuses the generation for good) rather than
// a materializer forget.
func handleEditDeltaGenerationInvalidationWith(ev store_sqlite.GenerationInvalidation, authoritative bool) {
	if ev.StoreCore == nil {
		return
	}
	editDeltaCacheInvalidations.Add(1)
	// Before any cache is evicted: an admission checking under a cache's lock
	// then either lands before that cache's eviction below or sees its key
	// invalidated (edit_delta_invalidated_keys.go).
	recordEditDeltaInvalidation(ev, authoritative)

	// 1. Unified stack registry.
	var detached []*graph.BaseProjectionCache
	var freedStacks int64
	editDeltaStackReg.mu.Lock()
	keptLRU := editDeltaStackReg.lru[:0]
	for _, k := range editDeltaStackReg.lru {
		entry := editDeltaStackReg.byKey[k]
		if entry == nil {
			continue
		}
		if metaMatchesInvalidation(entry.meta, ev) {
			delete(editDeltaStackReg.byKey, k)
			freedStacks += entry.indexerBytes()
			if entry.base != nil {
				detached = append(detached, entry.base)
				entry.base = nil
			}
			entry.clearPriorViewsLocked()
			entry.belowRows = nil
			entry.provides = providesStack{}
			entry.hasProvides = false
			entry.paramIndex = nil
			entry.deps = nil
			entry.belowBytes, entry.providesBytes, entry.paramBytes, entry.depsBytes = 0, 0, 0, 0
			continue
		}
		keptLRU = append(keptLRU, k)
	}
	clear(editDeltaStackReg.lru[len(keptLRU):])
	editDeltaStackReg.lru = keptLRU
	editDeltaStackReg.mu.Unlock()
	if freedStacks > 0 {
		editDeltaBudget.Release(freedStacks)
	}
	for _, b := range detached {
		b.Detach()
	}

	// 2. Contract registry cache.
	var freedContracts int64
	editDeltaContractCache.Lock()
	keptContracts := editDeltaContractCache.entries[:0]
	for _, entry := range editDeltaContractCache.entries {
		if metaMatchesInvalidation(entry.meta, ev) {
			freedContracts += entry.bytes
			continue
		}
		keptContracts = append(keptContracts, entry)
	}
	clear(editDeltaContractCache.entries[len(keptContracts):])
	editDeltaContractCache.entries = keptContracts
	editDeltaContractCache.Unlock()
	if freedContracts > 0 {
		editDeltaBudget.Release(freedContracts)
	}

	// 3. Go file inventories.
	var freedInv int64
	editDeltaGoInventories.Lock()
	keptInv := editDeltaGoInventories.entries[:0]
	for _, entry := range editDeltaGoInventories.entries {
		if metaMatchesInvalidation(entry.meta, ev) {
			freedInv += entry.bytes
			continue
		}
		keptInv = append(keptInv, entry)
	}
	clear(editDeltaGoInventories.entries[len(keptInv):])
	editDeltaGoInventories.entries = keptInv
	editDeltaGoInventories.Unlock()
	if freedInv > 0 {
		editDeltaBudget.Release(freedInv)
	}

	// 4. Go ownership lookups (only stack-keyed entries carry meta; commit-keyed
	// entries have zero meta and remain untouched).
	editDeltaGoOwnershipLookups.Lock()
	keptOwnKeys := editDeltaGoOwnershipLookups.keys[:0]
	for _, k := range editDeltaGoOwnershipLookups.keys {
		entry, ok := editDeltaGoOwnershipLookups.entries[k]
		if !ok {
			continue
		}
		if metaMatchesInvalidation(entry.meta, ev) {
			delete(editDeltaGoOwnershipLookups.entries, k)
			continue
		}
		keptOwnKeys = append(keptOwnKeys, k)
	}
	clear(editDeltaGoOwnershipLookups.keys[len(keptOwnKeys):])
	editDeltaGoOwnershipLookups.keys = keptOwnKeys
	editDeltaGoOwnershipLookups.Unlock()

	// 5. Prior fingerprints.
	editDeltaPriorFingerprints.Lock()
	keptFPOrder := editDeltaPriorFingerprints.order[:0]
	for _, k := range editDeltaPriorFingerprints.order {
		entry, ok := editDeltaPriorFingerprints.entries[k]
		if !ok {
			continue
		}
		if metaMatchesInvalidation(entry.meta, ev) {
			delete(editDeltaPriorFingerprints.entries, k)
			continue
		}
		keptFPOrder = append(keptFPOrder, k)
	}
	clear(editDeltaPriorFingerprints.order[len(keptFPOrder):])
	editDeltaPriorFingerprints.order = keptFPOrder
	editDeltaPriorFingerprints.Unlock()

	// 6. Prewarm completion markers.
	editDeltaPrewarmed.Range(func(k, v any) bool {
		if meta, ok := v.(editDeltaKeyMeta); ok && metaMatchesInvalidation(meta, ev) {
			editDeltaPrewarmed.Delete(k)
		}
		return true
	})

	// 7. ChainLayerRows keepers.
	switch ev.Kind {
	case store_sqlite.GenerationInvalidationRetired:
		editDeltaChainLayers.Lock()
		keeper := editDeltaChainLayers.byStore[ev.StoreCore]
		editDeltaChainLayers.Unlock()
		if authoritative {
			keeper.Retire(ev.GenerationID)
		} else {
			keeper.Forget(ev.GenerationID)
		}
	case store_sqlite.GenerationInvalidationEpochAdvanced:
		editDeltaChainLayers.Lock()
		keeper := editDeltaChainLayers.byStore[ev.StoreCore]
		editDeltaChainLayers.Unlock()
		keeper.ForgetBeforeEpoch(ev.GenerationID, ev.NewEpoch)
	case store_sqlite.GenerationInvalidationStoreClosed:
		editDeltaChainLayers.Lock()
		keeper := editDeltaChainLayers.byStore[ev.StoreCore]
		delete(editDeltaChainLayers.byStore, ev.StoreCore)
		editDeltaChainLayers.Unlock()
		keeper.Close()
	}
}

// Byte estimators for indexer-owned edit-delta caches.

const (
	editDeltaContractOverhead   int64 = 224
	editDeltaShapeOverhead      int64 = 64
	editDeltaShapeFieldOverhead int64 = 80
	editDeltaProvidesOverhead   int64 = 48
	editDeltaParamEntryOverhead int64 = 48
	editDeltaMetaEntryOverhead  int64 = 48
	editDeltaContractMetaDepth        = 2
)

func estimateContractsBytes(key string, list []contracts.Contract) int64 {
	n := graph.EstimateMapEntryBytes(len(key))
	for _, c := range list {
		n += editDeltaContractOverhead +
			int64(len(c.ID)+len(string(c.Type))+len(string(c.Role))+len(c.SymbolID)+
				len(c.FilePath)+len(c.RepoPrefix)+len(c.WorkspaceID)+len(c.ProjectID)) +
			estimateContractMetaBytes(c.Meta, 0)
	}
	return n
}

func estimateContractMetaBytes(m map[string]any, depth int) int64 {
	if len(m) == 0 {
		return 0
	}
	var n int64
	for k, v := range m {
		n += editDeltaMetaEntryOverhead + int64(len(k))
		n += estimateContractMetaValueBytes(v, depth)
	}
	return n
}

func estimateContractMetaValueBytes(v any, depth int) int64 {
	switch x := v.(type) {
	case string:
		return int64(len(x))
	case []string:
		return graph.EstimateStringSliceBytes(x)
	case []any:
		n := int64(len(x)) * 16
		if depth < editDeltaContractMetaDepth {
			for _, elem := range x {
				n += estimateContractMetaValueBytes(elem, depth+1)
			}
		}
		return n
	case map[string]any:
		if depth >= editDeltaContractMetaDepth {
			return int64(len(x)) * editDeltaMetaEntryOverhead
		}
		return estimateContractMetaBytes(x, depth+1)
	case []map[string]any:
		n := int64(len(x)) * 8
		for _, elem := range x {
			if depth >= editDeltaContractMetaDepth {
				n += int64(len(elem)) * editDeltaMetaEntryOverhead
			} else {
				n += estimateContractMetaBytes(elem, depth+1)
			}
		}
		return n
	case *contracts.Shape:
		if x == nil {
			return 0
		}
		n := editDeltaShapeOverhead + int64(len(x.Kind)) + graph.EstimateStringSliceBytes(x.Notes)
		for _, f := range x.Fields {
			n += editDeltaShapeFieldOverhead + int64(len(f.Name)+len(f.Type)+len(f.JSONTag)+len(f.Comment))
		}
		return n
	default:
		return 0
	}
}

func estimateProvidesRowsBytes(key string, rows []providesRow) int64 {
	n := graph.EstimateMapEntryBytes(len(key))
	for _, r := range rows {
		n += editDeltaProvidesOverhead + int64(len(r.repo)+len(r.file)) + graph.EstimateEdgeBytes(r.edge)
	}
	return n
}

// estimateProvidesStackBytes adds a complete stack's index to its rows: the
// rows grouped by repository and three position lists.
func estimateProvidesStackBytes(key string, stack providesStack) int64 {
	n := estimateProvidesRowsBytes(key, stack.rows)
	if x := stack.index; x != nil {
		n += int64(len(stack.rows))*8 + int64(len(x.repoPos)+len(x.bySource)+len(x.byTarget)+len(x.unplaced))*4
		for repo := range x.byRepo {
			n += graph.EstimateMapEntryBytes(len(repo)) + 24
		}
	}
	return n
}

func estimateDepRowsBytes(repo string, rows []graph.RepoNodeIdentity) int64 {
	return graph.EstimateMapEntryBytes(len(repo)) + graph.EstimateRepoNodeIdentitiesBytes(rows)
}

func estimateGoInventoryBytes(key string, files []string) int64 {
	return graph.EstimateMapEntryBytes(len(key)) + graph.EstimateStringSliceBytes(files)
}

func estimateParamTableBytes(calleeID string, table map[int]string) int64 {
	n := graph.EstimateMapEntryBytes(len(calleeID))
	for _, paramID := range table {
		n += editDeltaParamEntryOverhead + int64(len(paramID))
	}
	return n
}

func estimateBelowRowsBytes(path string, nodes []*graph.Node, recorded []*graph.Edge) int64 {
	return graph.EstimateMapEntryBytes(len(path)) + graph.EstimateNodesBytes(nodes) + graph.EstimateEdgesBytes(recorded)
}
