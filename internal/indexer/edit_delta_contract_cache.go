package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

// The contract registry a per-file delta starts from, kept across deltas.
//
// A delta's engine loads its repository's contract registry from the view
// below (ensureIncrementalContractRegistry): an indexed read of every
// provides / consumes edge and contract node of the repository, 170-310 ms per
// delta on a real repository. Successive deltas of one checkout stand on the
// same view below (every build is direct over the checkout's commit
// generation until the commit moves), and a view whose generations are all
// immutable reads the same rows every time: payload generations are sealed
// when published, and catalog generation IDs are never reused (AUTOINCREMENT).
// Generation zero is the one mutable generation, so a view that composes it
// (commitLayerBase.stack is nil) is never cached.
//
// A working-tree edit stands on the dirty chain the previous edits published
// (commitLayerBase.chainDepth): the per-stack caches are keyed by the stack
// below the chain, so consecutive edits on one commit share them, and each
// delta composes the chain's layers per read (graph.DeltaWriter's
// SetChainGenerations). The contract registry alone is not composed per read
// and stays keyed by the whole stack.
//
// The registry is loaded before the engine writes anything, so it is the
// view below's registry exactly; each delta gets its own copy, which its
// engine then edits.

type editDeltaContractCacheEntry struct {
	key       string
	meta      editDeltaKeyMeta
	contracts []contracts.Contract
	bytes     int64
}

var editDeltaContractCache struct {
	sync.Mutex
	entries []editDeltaContractCacheEntry // most recent last
}

// editDeltaContractCacheKey is the identity of the registry a delta over base
// would load, false when base is not an immutable stack.
func editDeltaContractCacheKey(base graph.Reader, store any, repoPrefix, workspaceID, projectID string) (string, bool) {
	layer, ok := base.(commitLayerBase)
	if !ok || len(layer.stack) == 0 || repoPrefix == "" {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%p\x00%s\x00%s\x00%s", editDeltaStoreIdentity(store), repoPrefix, workspaceID, projectID)
	// A generation's rows change after publication only through a derived-row
	// correction, which advances its correction epoch: every per-stack cache
	// keyed here (the base projection cache, the below rows, the contract
	// registry, the prior fingerprints) is a new entry once one of its
	// generations was corrected.
	epochs, _ := store.(interface{ GenerationCorrectionEpoch(int64) uint64 })
	// Over a dirty chain the key is the stack below the chain: a delta
	// composes the chain's layers over the kept answers per read, so every
	// consecutive edit on one commit shares them.
	stack := layer.commitStack()
	if len(stack) == 0 {
		return "", false
	}
	for _, gen := range stack {
		if gen <= 0 {
			return "", false
		}
		fmt.Fprintf(&b, "\x00%d", gen)
		if epochs != nil {
			if epoch := epochs.GenerationCorrectionEpoch(gen); epoch > 0 {
				fmt.Fprintf(&b, ".%d", epoch)
			}
		}
	}
	return b.String(), true
}

// seedEditDeltaContractRegistry installs the cached registry of base on idx,
// or loads it (from idx's view, before any write) and caches it. It reports
// whether the registry came from the cache.
func seedEditDeltaContractRegistry(idx *Indexer, key string) bool {
	return seedEditDeltaContractRegistryFor(idx, key, editDeltaBaseKeyFromScopeKey(key), true)
}

func seedEditDeltaContractRegistryFor(idx *Indexer, key, keepBaseKey string, allowEvict bool) bool {
	if editDeltaBudget.Limit() <= 0 {
		idx.ensureIncrementalContractRegistry()
		return false
	}
	editDeltaContractCache.Lock()
	for i := len(editDeltaContractCache.entries) - 1; i >= 0; i-- {
		entry := editDeltaContractCache.entries[i]
		if entry.key != key {
			continue
		}
		copy(editDeltaContractCache.entries[i:], editDeltaContractCache.entries[i+1:])
		editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = entry
		editDeltaContractCache.Unlock()
		idx.contractRegistry = registryOf(entry.contracts)
		return true
	}
	countCapped := !allowEvict && len(editDeltaContractCache.entries) >= editDeltaMaxContractEntries
	editDeltaContractCache.Unlock()

	loaded := idx.ensureIncrementalContractRegistry()
	if countCapped || editDeltaBudget.Limit() <= 0 {
		return false
	}
	snapshot := copyContracts(loaded.ByRepo(idx.repoPrefix))
	storeEditDeltaContractRegistryFor(key, keepBaseKey, snapshot, allowEvict)
	return false
}

// registryOf builds a registry holding a private copy of list, in order.
func registryOf(list []contracts.Contract) *contracts.Registry {
	reg := contracts.NewRegistry()
	for _, c := range copyContracts(list) {
		reg.Add(c)
	}
	return reg
}

// copyContracts copies list deeply enough that no two registries share a
// mutable Meta value.
func copyContracts(list []contracts.Contract) []contracts.Contract {
	out := make([]contracts.Contract, len(list))
	for i, c := range list {
		c.Meta = copyContractMetaMap(c.Meta)
		out[i] = c
	}
	return out
}

func copyContractMetaMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = copyContractMetaValue(v)
	}
	return out
}

func copyContractMetaValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return copyContractMetaMap(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = copyContractMetaValue(e)
		}
		return out
	case []string:
		return append([]string(nil), x...)
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, value := range x {
			out[i] = copyContractMetaMap(value)
		}
		return out
	case *contracts.Shape:
		if x == nil {
			return (*contracts.Shape)(nil)
		}
		out := *x
		out.Fields = append([]contracts.ShapeField(nil), x.Fields...)
		out.Notes = append([]string(nil), x.Notes...)
		return &out
	default:
		return v
	}
}

// editDeltaBaseCacheKey is editDeltaContractCacheKey without the repository
// scope: the cache holds the bottom store's answers for every repository.
func editDeltaBaseCacheKey(base graph.Reader, store any) (string, bool) {
	return editDeltaContractCacheKey(base, store, "*", "", "")
}

// editDeltaRegistryKey is the contract registry's key for a delta over base:
// the whole stack's, the dirty chain included, since the registry is not
// composed per read.
func editDeltaRegistryKey(base graph.Reader, store any, repoPrefix, workspaceID, projectID string) (string, bool) {
	return editDeltaContractCacheKey(wholeStack(base), store, repoPrefix, workspaceID, projectID)
}

// wholeStack is base keyed by its whole stack, the dirty chain included: the
// key of a cache the chain is not composed over per read.
func wholeStack(base graph.Reader) graph.Reader {
	if layer, ok := base.(commitLayerBase); ok && layer.chainDepth > 0 {
		layer.chainDepth = 0
		return layer
	}
	return base
}

// installEditDeltaStackCache installs the per-stack projection cache on a
// delta over base. Over a dirty chain (base's chainDepth) the cache is the
// one kept for the stack below the chain and the delta is told the chain's
// generations, so it composes them per read; a view whose layers do not end
// in those generations is keyed by its whole stack instead. keyBase is the
// base the delta's per-stack keys are then taken from, and cacheBase the view
// its caches are loaded from (the view below the chain, or base).
func installEditDeltaStackCache(dw *graph.DeltaWriter, base graph.Reader, store any) (keyBase, cacheBase graph.Reader) {
	keyBase, cacheBase = base, base
	// A live store at an address a closed one held has its token cleared
	// before any of its keys are admitted (edit_delta_invalidated_keys.go).
	editDeltaStoreLive(store)
	if layer, ok := base.(commitLayerBase); ok && layer.chainDepth > 0 {
		if key, ok := editDeltaBaseCacheKey(base, store); ok {
			chain := layer.chainGenerations()
			epochs := make([]uint64, len(chain))
			if withEpochs, ok := store.(interface{ GenerationCorrectionEpoch(int64) uint64 }); ok {
				for i, gen := range chain {
					epochs[i] = withEpochs.GenerationCorrectionEpoch(gen)
				}
			}
			dw.SetChainGenerations(chain, epochs)
			// Probe ChainSplitBase using an unregistered disabled cache so an
			// unsplit fallback never inserts a shell entry or triggers eviction.
			dw.SetBaseProjectionCache(graph.NewBaseProjectionCacheWithBudget(0, nil, nil))
			if below, split := dw.ChainSplitBase(); split {
				dw.SetBaseProjectionCache(editDeltaBaseCacheFor(key, store))
				if editDeltaBudget.Limit() > 0 {
					dw.SetChainLayerRows(editDeltaChainLayerRowsFor(store))
				}
				return base, below
			}
			dw.SetChainGenerations(nil, nil)
			dw.SetBaseProjectionCache(nil)
		}
		keyBase, cacheBase = wholeStack(base), base
	}
	if key, ok := editDeltaBaseCacheKey(keyBase, store); ok {
		dw.SetBaseProjectionCache(editDeltaBaseCacheFor(key, store))
	}
	return keyBase, cacheBase
}

// The dirty chain's layers kept across deltas (graph.ChainLayerRows), one
// keeper per store: a chain layer is a published generation of that store,
// keyed there by its id and correction epoch.
var editDeltaChainLayers struct {
	sync.Mutex
	byStore map[any]*graph.ChainLayerRows
}

// editDeltaChainLayerRowsFor returns store's keeper, creating it on first use.
// Returns nil when edit-delta caching is disabled or store has closed.
//
// A store that reports Closed sets it before emitting
// GenerationInvalidationStoreClosed, whose observer drops and closes the
// keeper under editDeltaChainLayers. Checking Closed under the same lock means
// a lookup either publishes before the observer runs (which then closes the
// keeper) or sees the store closed: none publishes a keeper for a closed store.
func editDeltaChainLayerRowsFor(store any) *graph.ChainLayerRows {
	if editDeltaBudget.Limit() <= 0 {
		return nil
	}
	withClosed, _ := store.(interface{ Closed() bool })
	storeKey := editDeltaStoreIdentity(store)
	editDeltaChainLayers.Lock()
	defer editDeltaChainLayers.Unlock()
	if editDeltaBudget.Limit() <= 0 {
		return nil
	}
	if withClosed != nil && withClosed.Closed() {
		return nil
	}
	if editDeltaChainLayers.byStore == nil {
		editDeltaChainLayers.byStore = make(map[any]*graph.ChainLayerRows)
	}
	keeper := editDeltaChainLayers.byStore[storeKey]
	if keeper == nil {
		keeper = graph.NewChainLayerRows(0, 0)
		// A correction that advanced the epoch before its invalidation reached
		// the keeper (or before the keeper existed) is caught by the store's
		// lock-free epoch read.
		if withEpochs, ok := store.(interface{ GenerationCorrectionEpoch(int64) uint64 }); ok {
			keeper.SetEpochCheck(withEpochs.GenerationCorrectionEpoch)
		}
		// A load admitted after the store began closing, before its
		// StoreClosed observer closed the keeper, is refused here.
		if withClosed != nil {
			keeper.SetLiveCheck(func() bool { return !withClosed.Closed() })
		}
		editDeltaChainLayers.byStore[storeKey] = keeper
	}
	return keeper
}

func setEditDeltaChainLayerRowsForTest(store any, keeper *graph.ChainLayerRows) {
	storeKey := editDeltaStoreIdentity(store)
	editDeltaChainLayers.Lock()
	defer editDeltaChainLayers.Unlock()
	if editDeltaChainLayers.byStore == nil {
		editDeltaChainLayers.byStore = make(map[any]*graph.ChainLayerRows)
	}
	editDeltaChainLayers.byStore[storeKey] = keeper
}

// forgetEditDeltaChainLayer drops a generation that stopped being servable
// from store's keeper.
func forgetEditDeltaChainLayer(store any, generation int64) {
	storeKey := editDeltaStoreIdentity(store)
	editDeltaChainLayers.Lock()
	keeper := editDeltaChainLayers.byStore[storeKey]
	editDeltaChainLayers.Unlock()
	keeper.Forget(generation)
}

// resetEditDeltaChainLayers drops and closes every keeper (tests), so a
// load still running on a dropped keeper admits nothing.
func resetEditDeltaChainLayers() {
	editDeltaChainLayers.Lock()
	old := editDeltaChainLayers.byStore
	editDeltaChainLayers.byStore = nil
	editDeltaChainLayers.Unlock()
	for _, keeper := range old {
		keeper.Close()
	}
}

// Carrying the registry forward.
//
// The contract registry is not composed per read over a dirty chain
// (editDeltaRegistryKey), so a chained edit would reload it on every new
// stack. A delta keeps its registry exact as it goes
// (commitIncrementalContractFiles), and the generation it publishes is
// exactly the stack the next edit over it stands on: the delta's final
// registry is filed under that stack's key when the generation publishes. A
// correction of the generation moves its epoch, and with it the key.

// editDeltaRegistryCarry returns the function the build calls with the
// published generation's id, or nil when idx's registry was not keyed or
// caching is disabled.
func editDeltaRegistryCarry(idx *Indexer, base graph.Reader, store any, repoPrefix, workspaceID, projectID string) func(int64) {
	if editDeltaBudget.Limit() <= 0 {
		return nil
	}
	layer, ok := base.(commitLayerBase)
	if !ok || len(layer.stack) == 0 || idx == nil || idx.contractRegistry == nil {
		return nil
	}
	if _, keyed := editDeltaRegistryKey(base, store, repoPrefix, workspaceID, projectID); !keyed {
		return nil
	}
	keepBaseKey, _ := editDeltaBaseCacheKey(base, store)
	snapshot := copyContracts(idx.contractRegistry.ByRepo(repoPrefix))
	stack := append([]int64(nil), layer.stack...)
	return func(generation int64) {
		if generation <= 0 || editDeltaBudget.Limit() <= 0 {
			return
		}
		next := commitLayerBase{stack: append(append([]int64(nil), stack...), generation)}
		key, ok := editDeltaRegistryKey(next, store, repoPrefix, workspaceID, projectID)
		if !ok {
			return
		}
		storeEditDeltaContractRegistryFor(key, keepBaseKey, snapshot, true)
	}
}

// storeEditDeltaContractRegistry files contracts under key, replacing an
// entry already there.
func storeEditDeltaContractRegistry(key string, list []contracts.Contract) {
	storeEditDeltaContractRegistryFor(key, editDeltaBaseKeyFromScopeKey(key), list, true)
}

func storeEditDeltaContractRegistryFor(key, keepBaseKey string, list []contracts.Contract, allowEvict bool) {
	newBytes := estimateContractsBytes(key, list)
	meta := parseEditDeltaKeyMeta(key)
	limit := editDeltaBudget.Limit()
	if limit <= 0 {
		return
	}
	if newBytes > limit {
		if !allowEvict {
			return
		}
		editDeltaContractCache.Lock()
		var oldBytes int64
		for i, entry := range editDeltaContractCache.entries {
			if entry.key == key {
				oldBytes = entry.bytes
				copy(editDeltaContractCache.entries[i:], editDeltaContractCache.entries[i+1:])
				editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = editDeltaContractCacheEntry{}
				editDeltaContractCache.entries = editDeltaContractCache.entries[:len(editDeltaContractCache.entries)-1]
				break
			}
		}
		editDeltaContractCache.Unlock()
		if oldBytes > 0 {
			editDeltaBudget.Release(oldBytes)
		}
		return
	}
	if !editDeltaBudget.HasHeadroom(newBytes) {
		editDeltaContractCache.Lock()
		if editDeltaBudget.Limit() <= 0 {
			editDeltaContractCache.Unlock()
			return
		}
		need := newBytes
		for i, entry := range editDeltaContractCache.entries {
			if entry.key != key {
				continue
			}
			oldBytes := entry.bytes
			if newBytes <= oldBytes {
				updated := editDeltaContractCacheEntry{key: key, meta: meta, contracts: list, bytes: newBytes}
				copy(editDeltaContractCache.entries[i:], editDeltaContractCache.entries[i+1:])
				editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = updated
				editDeltaContractCache.Unlock()
				if diff := oldBytes - newBytes; diff > 0 {
					editDeltaBudget.Release(diff)
				}
				return
			}
			need = newBytes - oldBytes
			break
		}
		editDeltaContractCache.Unlock()
		if allowEvict && need > 0 && !editDeltaBudget.HasHeadroom(need) && !editDeltaMetaInvalidated(meta) {
			evictEditDeltaForHeadroom(key, keepBaseKey, need, true)
		}
	}

	editDeltaContractCache.Lock()
	defer editDeltaContractCache.Unlock()
	if editDeltaBudget.Limit() <= 0 || editDeltaMetaInvalidated(meta) {
		return
	}
	idx := -1
	for i, entry := range editDeltaContractCache.entries {
		if entry.key == key {
			idx = i
			break
		}
	}
	if idx >= 0 {
		oldBytes := editDeltaContractCache.entries[idx].bytes
		if newBytes <= oldBytes {
			updated := editDeltaContractCacheEntry{key: key, meta: meta, contracts: list, bytes: newBytes}
			copy(editDeltaContractCache.entries[idx:], editDeltaContractCache.entries[idx+1:])
			editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = updated
			if diff := oldBytes - newBytes; diff > 0 {
				editDeltaBudget.Release(diff)
			}
			return
		}
		if editDeltaBudget.TryReserve(newBytes - oldBytes) {
			updated := editDeltaContractCacheEntry{key: key, meta: meta, contracts: list, bytes: newBytes}
			copy(editDeltaContractCache.entries[idx:], editDeltaContractCache.entries[idx+1:])
			editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = updated
			return
		}
		if !allowEvict {
			return
		}
		copy(editDeltaContractCache.entries[idx:], editDeltaContractCache.entries[idx+1:])
		editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = editDeltaContractCacheEntry{}
		editDeltaContractCache.entries = editDeltaContractCache.entries[:len(editDeltaContractCache.entries)-1]
		editDeltaBudget.Release(oldBytes)
		return
	}
	if !allowEvict && len(editDeltaContractCache.entries) >= editDeltaMaxContractEntries {
		return
	}
	if !editDeltaBudget.TryReserve(newBytes) {
		return
	}
	editDeltaContractCache.entries = append(editDeltaContractCache.entries, editDeltaContractCacheEntry{
		key:       key,
		meta:      meta,
		contracts: list,
		bytes:     newBytes,
	})
	for len(editDeltaContractCache.entries) > editDeltaMaxContractEntries {
		oldest := editDeltaContractCache.entries[0]
		copy(editDeltaContractCache.entries, editDeltaContractCache.entries[1:])
		editDeltaContractCache.entries[len(editDeltaContractCache.entries)-1] = editDeltaContractCacheEntry{}
		editDeltaContractCache.entries = editDeltaContractCache.entries[:len(editDeltaContractCache.entries)-1]
		editDeltaBudget.Release(oldest.bytes)
		editDeltaCacheEvictions.Add(1)
	}
}

// editDeltaKeyDigest is a short stable digest of a per-stack key for logs.
func editDeltaKeyDigest(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:6])
}
