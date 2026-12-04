package indexer

import (
	"fmt"
	"sync"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Invalidated keys.
//
// Every edit-delta cache keys its entries by the store's core token (the %p of
// its CoreIdentity) and the stack's generations with their correction epochs,
// and drops them on the store's GenerationInvalidation events. An admission
// that runs after that eviction (an edit or prewarm whose unlocked read
// spanned the event, or a first lookup after it) would put an entry for the
// dead key back, holding budget and displacing live stacks until the LRU
// reached it.
//
// The invalidation handler records each terminal event here before it evicts
// any cache: a closed store, an authoritatively retired generation, and a
// generation's correction epoch floor. Every admission checks its key against
// the records under the lock that cache's eviction takes, in the same critical
// section that inserts. An admission therefore either lands before that
// cache's eviction (which then drops it) or sees its key invalidated. The
// records' own lock is a leaf: it is taken inside each cache's lock and never
// the other way round. Admissions also check before evicting for headroom, so
// a fill for a dead key does not displace a live one.
//
// A materializer forget (a non-authoritative Retired) is not recorded: the
// materializer forgets on any failed open, transient ones included, and a
// generation it forgot can be served again. A real retirement arrives from the
// store as its own, authoritative event.
//
// A token is an address, which the allocator can hand to a later store. Store
// closure is terminal for the token's records: closing drops the store's
// generation records, and a generation event delivered after the close (a
// correction or retirement that committed before Close and was emitted after
// it) records nothing. The event holds the core, so its address cannot be
// reused while it is in flight, and the core's own Closed flag, set before
// Close emits StoreClosed and read under the records' lock, identifies it as
// late even after the bounded closed set dropped the token. Once the address
// is reused, the first sign of the live store (an entry point that holds the
// store itself, editDeltaStoreLive, or a generation event from the live core)
// clears the closed token and every generation record under it before any of
// the new store's records or keys are admitted. Each record set is bounded;
// past its bound the oldest record is dropped.

const (
	// editDeltaMaxClosedStores bounds the closed-store tokens remembered.
	editDeltaMaxClosedStores = 1024
	// editDeltaMaxRetiredGenerations bounds the retired generations remembered.
	editDeltaMaxRetiredGenerations = 4096
	// editDeltaMaxEpochFloors bounds the generation epoch floors remembered.
	editDeltaMaxEpochFloors = 4096
)

// editDeltaStoreGen names one generation of one store.
type editDeltaStoreGen struct {
	token string
	gen   int64
}

// editDeltaBoundedRecords is a map that remembers insertion order and drops
// its oldest key past a bound.
type editDeltaBoundedRecords[K comparable, V any] struct {
	m     map[K]V
	order []K // keys, oldest first
}

func (r *editDeltaBoundedRecords[K, V]) get(k K) (V, bool) {
	v, ok := r.m[k]
	return v, ok
}

// put sets k to v, appending k when it is new and dropping the oldest key
// past max; the dropped key is returned with dropped=true.
func (r *editDeltaBoundedRecords[K, V]) put(k K, v V, max int) (oldest K, dropped bool) {
	if _, ok := r.m[k]; ok {
		r.m[k] = v
		return oldest, false
	}
	if r.m == nil {
		r.m = make(map[K]V)
	}
	r.m[k] = v
	r.order = append(r.order, k)
	if len(r.order) <= max {
		return oldest, false
	}
	oldest = r.order[0]
	delete(r.m, oldest)
	var zero K
	copy(r.order, r.order[1:])
	r.order[len(r.order)-1] = zero
	r.order = r.order[:len(r.order)-1]
	return oldest, true
}

// deleteWhere drops every key drop reports true for.
func (r *editDeltaBoundedRecords[K, V]) deleteWhere(drop func(K) bool) {
	if len(r.m) == 0 {
		return
	}
	kept := r.order[:0]
	for _, k := range r.order {
		if drop(k) {
			delete(r.m, k)
			continue
		}
		kept = append(kept, k)
	}
	clear(r.order[len(kept):])
	r.order = kept
}

func (r *editDeltaBoundedRecords[K, V]) len() int { return len(r.m) }

var editDeltaInvalidated struct {
	sync.Mutex
	closed     editDeltaBoundedRecords[string, struct{}]
	retired    editDeltaBoundedRecords[editDeltaStoreGen, struct{}]
	epochFloor editDeltaBoundedRecords[editDeltaStoreGen, uint64]
}

// editDeltaStoreToken is the store token cache keys carry for core.
func editDeltaStoreToken(core any) string { return fmt.Sprintf("%p", core) }

// recordEditDeltaInvalidation records ev so no cache admits a key it
// invalidated from then on. authoritative is as for
// handleEditDeltaGenerationInvalidationWith: only an authoritative Retired is
// a terminal retirement.
func recordEditDeltaInvalidation(ev store_sqlite.GenerationInvalidation, authoritative bool) {
	if ev.StoreCore == nil {
		return
	}
	token := editDeltaStoreToken(ev.StoreCore)
	editDeltaInvalidated.Lock()
	defer editDeltaInvalidated.Unlock()
	switch ev.Kind {
	case store_sqlite.GenerationInvalidationStoreClosed:
		if oldest, dropped := editDeltaInvalidated.closed.put(token, struct{}{}, editDeltaMaxClosedStores); dropped {
			dropEditDeltaGenRecordsLocked(oldest)
		}
		// The closed token covers every generation of the store.
		dropEditDeltaGenRecordsLocked(token)
	case store_sqlite.GenerationInvalidationRetired:
		if !authoritative || ev.GenerationID <= 0 || !editDeltaGenEventForLiveStoreLocked(ev.StoreCore, token) {
			return
		}
		editDeltaInvalidated.retired.put(editDeltaStoreGen{token, ev.GenerationID}, struct{}{}, editDeltaMaxRetiredGenerations)
	case store_sqlite.GenerationInvalidationEpochAdvanced:
		if ev.GenerationID <= 0 || ev.NewEpoch == 0 || !editDeltaGenEventForLiveStoreLocked(ev.StoreCore, token) {
			return
		}
		k := editDeltaStoreGen{token, ev.GenerationID}
		if floor, ok := editDeltaInvalidated.epochFloor.get(k); ok && floor >= ev.NewEpoch {
			return
		}
		editDeltaInvalidated.epochFloor.put(k, ev.NewEpoch, editDeltaMaxEpochFloors)
	}
}

// markEditDeltaStoreClosed records that the store with core closed.
func markEditDeltaStoreClosed(core any) {
	recordEditDeltaInvalidation(store_sqlite.GenerationInvalidation{
		StoreCore: core,
		Kind:      store_sqlite.GenerationInvalidationStoreClosed,
	}, true)
}

func dropEditDeltaGenRecordsLocked(token string) {
	ofToken := func(k editDeltaStoreGen) bool { return k.token == token }
	editDeltaInvalidated.retired.deleteWhere(ofToken)
	editDeltaInvalidated.epochFloor.deleteWhere(ofToken)
}

// editDeltaCoreClosed reports whether core says its store closed; known is
// false for a core that cannot say (a bare token in tests).
func editDeltaCoreClosed(core any) (closed, known bool) {
	c, ok := core.(interface{ Closed() bool })
	if !ok {
		return false, false
	}
	return c.Closed(), true
}

// editDeltaGenEventForLiveStoreLocked reports whether a generation event from
// core may be recorded under token. An event for a closed store is late and
// records nothing: core reports Closed, or token is recorded closed and core
// cannot say otherwise. An event from a live core whose token is recorded
// closed stands at a reused address, and the old store's token and records are
// cleared first.
func editDeltaGenEventForLiveStoreLocked(core any, token string) bool {
	closed, known := editDeltaCoreClosed(core)
	if closed {
		return false
	}
	if _, recorded := editDeltaInvalidated.closed.get(token); recorded {
		if !known {
			return false
		}
		clearEditDeltaReusedTokenLocked(token)
	}
	return true
}

// clearEditDeltaReusedTokenLocked forgets a closed store's token and every
// generation record under it, once a live store holds its address.
func clearEditDeltaReusedTokenLocked(token string) {
	editDeltaInvalidated.closed.deleteWhere(func(t string) bool { return t == token })
	dropEditDeltaGenRecordsLocked(token)
}

// editDeltaStoreLive reports whether edit-delta state may be admitted for
// store: false once it reports Closed. A live store whose token is recorded
// closed stands at a reused address, and the old store's token and generation
// records are cleared. Closed is read
// under the records' lock, so a clear never undoes the record of a store that
// is closing: Close sets the flag before its observer records the token.
func editDeltaStoreLive(store any) bool {
	withClosed, _ := store.(interface{ Closed() bool })
	core := editDeltaStoreIdentity(store)
	editDeltaInvalidated.Lock()
	defer editDeltaInvalidated.Unlock()
	if withClosed != nil && withClosed.Closed() {
		return false
	}
	if core == nil || editDeltaInvalidated.closed.len() == 0 {
		return true
	}
	token := editDeltaStoreToken(core)
	if _, ok := editDeltaInvalidated.closed.get(token); ok {
		clearEditDeltaReusedTokenLocked(token)
	}
	return true
}

// editDeltaMetaInvalidated reports whether a key's meta names a store that
// closed, a generation retired, or a generation at an epoch below its floor.
// A key that names no store (meta not ok) is never invalidated. Callers
// admitting an entry hold the lock their cache's eviction takes.
func editDeltaMetaInvalidated(meta editDeltaKeyMeta) bool {
	if !meta.ok {
		return false
	}
	editDeltaInvalidated.Lock()
	defer editDeltaInvalidated.Unlock()
	if _, closed := editDeltaInvalidated.closed.get(meta.storeToken); closed {
		return true
	}
	for _, g := range meta.gens {
		k := editDeltaStoreGen{meta.storeToken, g.gen}
		if _, retired := editDeltaInvalidated.retired.get(k); retired {
			return true
		}
		if floor, ok := editDeltaInvalidated.epochFloor.get(k); ok && g.epoch < floor {
			return true
		}
	}
	return false
}

// editDeltaKeyInvalidated is editDeltaMetaInvalidated for a cache key. It
// parses the key only while some invalidation is recorded.
func editDeltaKeyInvalidated(key string) bool {
	editDeltaInvalidated.Lock()
	none := editDeltaInvalidated.closed.len() == 0 &&
		editDeltaInvalidated.retired.len() == 0 &&
		editDeltaInvalidated.epochFloor.len() == 0
	editDeltaInvalidated.Unlock()
	if none {
		return false
	}
	return editDeltaMetaInvalidated(parseEditDeltaKeyMeta(key))
}

// editDeltaInvalidatedFor reports whether key may not be admitted: store
// itself reports Closed, or key is recorded invalidated.
func editDeltaInvalidatedFor(key string, store any) bool {
	if withClosed, ok := store.(interface{ Closed() bool }); ok && withClosed.Closed() {
		return true
	}
	return editDeltaKeyInvalidated(key)
}

// resetEditDeltaInvalidated forgets every invalidation record (tests).
func resetEditDeltaInvalidated() {
	editDeltaInvalidated.Lock()
	editDeltaInvalidated.closed = editDeltaBoundedRecords[string, struct{}]{}
	editDeltaInvalidated.retired = editDeltaBoundedRecords[editDeltaStoreGen, struct{}]{}
	editDeltaInvalidated.epochFloor = editDeltaBoundedRecords[editDeltaStoreGen, uint64]{}
	editDeltaInvalidated.Unlock()
}
