package store_sqlite

import (
	"sync"
	"sync/atomic"
)

// GenerationInvalidationKind classifies authoritative store_sqlite lifecycle
// events that invalidate cached projections over a generation.
type GenerationInvalidationKind uint8

const (
	// GenerationInvalidationRetired fires when a generation is fenced for
	// retirement (or its catalog row removed during quantum retirement).
	GenerationInvalidationRetired GenerationInvalidationKind = iota + 1
	// GenerationInvalidationEpochAdvanced fires after a derived-row correction
	// commits and advances the generation's correction epoch.
	GenerationInvalidationEpochAdvanced
	// GenerationInvalidationStoreClosed fires when the owning store closes.
	GenerationInvalidationStoreClosed
)

// GenerationInvalidation describes an authoritative invalidation event for a
// store core.
type GenerationInvalidation struct {
	StoreCore    any
	GenerationID int64
	NewEpoch     uint64
	Kind         GenerationInvalidationKind
}

type generationInvalidationSlot struct {
	id uint64
	fn func(GenerationInvalidation)
}

var (
	generationInvalidationMu      sync.Mutex
	generationInvalidationNextID  uint64
	generationInvalidationClients atomic.Pointer[[]generationInvalidationSlot]
)

// RegisterGenerationInvalidationObserver registers fn to receive authoritative
// generation invalidation events. Observers are invoked outside SQLite
// transactions and Store.writeMu via a lock-free snapshot and must never call
// back into store_sqlite.
func RegisterGenerationInvalidationObserver(fn func(GenerationInvalidation)) (unregister func()) {
	if fn == nil {
		return func() {}
	}
	generationInvalidationMu.Lock()
	generationInvalidationNextID++
	id := generationInvalidationNextID
	var next []generationInvalidationSlot
	if cur := generationInvalidationClients.Load(); cur != nil {
		next = make([]generationInvalidationSlot, len(*cur)+1)
		copy(next, *cur)
		next[len(*cur)] = generationInvalidationSlot{id: id, fn: fn}
	} else {
		next = []generationInvalidationSlot{{id: id, fn: fn}}
	}
	generationInvalidationClients.Store(&next)
	generationInvalidationMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			generationInvalidationMu.Lock()
			defer generationInvalidationMu.Unlock()
			cur := generationInvalidationClients.Load()
			if cur == nil {
				return
			}
			next := make([]generationInvalidationSlot, 0, len(*cur))
			for _, slot := range *cur {
				if slot.id != id {
					next = append(next, slot)
				}
			}
			generationInvalidationClients.Store(&next)
		})
	}
}

func emitGenerationInvalidation(ev GenerationInvalidation) {
	if ev.StoreCore == nil {
		return
	}
	cur := generationInvalidationClients.Load()
	if cur == nil {
		return
	}
	for _, slot := range *cur {
		slot.fn(ev)
	}
}
