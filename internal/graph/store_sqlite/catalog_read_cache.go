package store_sqlite

import "sync"

const catalogReadCacheLimit = 256

type catalogRootKey struct {
	paths  string
	folded bool
}

type catalogRouteResult struct {
	route   CheckoutRoute
	present bool
}

// Catalog writers serialize on writeMu. An odd epoch covers a statement or
// COMMIT that can make new rows visible. Readers then use SQLite directly;
// neither a late cancellation nor a concurrent miss can revive an old entry.
func (s *Store) beginCatalogWrite() func() {
	s.catalogReadEpoch.Add(1)
	return func() { s.catalogReadEpoch.Add(1) }
}

// Each map is cleared lazily on its first fill after a catalog write. No cache
// lock spans a database call. Cached slices are immutable; callers get copies.
type catalogReadCache[K comparable, V any] struct {
	mu      sync.RWMutex
	epoch   uint64
	entries map[K]V
}

func (c *catalogReadCache[K, V]) get(s *Store, key K) (value V, epoch uint64, hit bool) {
	epoch = s.catalogReadEpoch.Load()
	if epoch%2 != 0 || s.Closed() {
		return value, epoch, false
	}
	c.mu.RLock()
	if c.epoch == epoch {
		value, hit = c.entries[key]
	}
	c.mu.RUnlock()
	return value, epoch, hit
}

func (c *catalogReadCache[K, V]) put(s *Store, key K, epoch uint64, value V) {
	if epoch%2 != 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.catalogReadEpoch.Load() != epoch || s.Closed() {
		return
	}
	if c.entries == nil {
		c.entries = make(map[K]V)
	} else if c.epoch != epoch || len(c.entries) >= catalogReadCacheLimit {
		clear(c.entries)
	}
	c.epoch = epoch
	c.entries[key] = value
}
