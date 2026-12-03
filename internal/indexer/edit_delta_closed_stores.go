package indexer

import (
	"fmt"
	"sync"
)

// Closed stores.
//
// Every edit-delta cache keys its entries by the store's core token (the %p of
// its CoreIdentity) and drops them on GenerationInvalidationStoreClosed. An
// admission that runs after that eviction (an edit or prewarm still in flight
// across Close, or a first lookup after it) would put an entry for the dead
// store back, holding budget and displacing live stacks until the LRU reached
// it.
//
// The StoreClosed observer records the store's token here before it evicts
// any cache, and every admission checks the token under the lock that cache's
// eviction takes, in the same critical section that inserts. An admission
// therefore either lands before that cache's eviction (which then drops it)
// or sees the store closed. The set's own lock is a leaf: it is taken inside
// each cache's lock and never the other way round.
//
// A token is an address, which the allocator can hand to a later store. The
// entry points that hold the store itself (installEditDeltaStackCache and the
// prewarm) clear a live store's token (editDeltaStoreLive) before any of its
// keys are admitted, so a reused address is not refused. The set is bounded;
// past the bound the oldest token is dropped.

// editDeltaMaxClosedStores bounds the closed-store tokens remembered.
const editDeltaMaxClosedStores = 1024

var editDeltaClosedStores struct {
	sync.Mutex
	tokens map[string]struct{}
	order  []string // tokens, oldest first
}

// editDeltaStoreToken is the store token cache keys carry for core.
func editDeltaStoreToken(core any) string { return fmt.Sprintf("%p", core) }

// markEditDeltaStoreClosed records that the store with core closed: no cache
// admits an entry keyed by its token from then on.
func markEditDeltaStoreClosed(core any) {
	if core == nil {
		return
	}
	token := editDeltaStoreToken(core)
	editDeltaClosedStores.Lock()
	defer editDeltaClosedStores.Unlock()
	if _, ok := editDeltaClosedStores.tokens[token]; ok {
		return
	}
	if editDeltaClosedStores.tokens == nil {
		editDeltaClosedStores.tokens = make(map[string]struct{})
	}
	editDeltaClosedStores.tokens[token] = struct{}{}
	editDeltaClosedStores.order = append(editDeltaClosedStores.order, token)
	if len(editDeltaClosedStores.order) > editDeltaMaxClosedStores {
		order := editDeltaClosedStores.order
		delete(editDeltaClosedStores.tokens, order[0])
		copy(order, order[1:])
		order[len(order)-1] = ""
		editDeltaClosedStores.order = order[:len(order)-1]
	}
}

// editDeltaStoreLive reports whether edit-delta state may be admitted for
// store: false once it reports Closed. A live store whose token is recorded
// closed stands at a reused address, and its token is cleared. Closed is read
// under the set's lock, so a clear never undoes the record of a store that
// is closing: Close sets the flag before its observer records the token.
func editDeltaStoreLive(store any) bool {
	withClosed, _ := store.(interface{ Closed() bool })
	core := editDeltaStoreIdentity(store)
	editDeltaClosedStores.Lock()
	defer editDeltaClosedStores.Unlock()
	if withClosed != nil && withClosed.Closed() {
		return false
	}
	if core == nil || len(editDeltaClosedStores.tokens) == 0 {
		return true
	}
	token := editDeltaStoreToken(core)
	if _, ok := editDeltaClosedStores.tokens[token]; !ok {
		return true
	}
	delete(editDeltaClosedStores.tokens, token)
	for i, t := range editDeltaClosedStores.order {
		if t == token {
			order := editDeltaClosedStores.order
			copy(order[i:], order[i+1:])
			order[len(order)-1] = ""
			editDeltaClosedStores.order = order[:len(order)-1]
			break
		}
	}
	return true
}

// editDeltaMetaStoreClosed reports whether the store a key's meta names has
// closed. A key that names no store (meta not ok) is never closed. Callers
// hold the lock their cache's eviction takes.
func editDeltaMetaStoreClosed(meta editDeltaKeyMeta) bool {
	if !meta.ok {
		return false
	}
	editDeltaClosedStores.Lock()
	defer editDeltaClosedStores.Unlock()
	_, closed := editDeltaClosedStores.tokens[meta.storeToken]
	return closed
}

// editDeltaKeyStoreClosed is editDeltaMetaStoreClosed for a cache key. It
// parses the key only while some store is recorded closed.
func editDeltaKeyStoreClosed(key string) bool {
	editDeltaClosedStores.Lock()
	none := len(editDeltaClosedStores.tokens) == 0
	editDeltaClosedStores.Unlock()
	if none {
		return false
	}
	return editDeltaMetaStoreClosed(parseEditDeltaKeyMeta(key))
}

// editDeltaStoreClosedFor reports whether key may not be admitted because its
// store has closed: store itself reports Closed, or key's token is recorded
// closed.
func editDeltaStoreClosedFor(key string, store any) bool {
	if withClosed, ok := store.(interface{ Closed() bool }); ok && withClosed.Closed() {
		return true
	}
	return editDeltaKeyStoreClosed(key)
}

// resetEditDeltaClosedStores forgets every closed-store token (tests).
func resetEditDeltaClosedStores() {
	editDeltaClosedStores.Lock()
	editDeltaClosedStores.tokens = nil
	editDeltaClosedStores.order = nil
	editDeltaClosedStores.Unlock()
}
