package mcp

import (
	"sync"

	"github.com/zzet/gortex/internal/indexer"
)

type watchedTierFixture struct {
	mutationTestWatcher
	mu    sync.RWMutex
	paths map[string]indexer.MutationTierState
}

func (w *watchedTierFixture) TierPaths() map[string]indexer.MutationTierState {
	w.mu.RLock()
	defer w.mu.RUnlock()
	copyPaths := make(map[string]indexer.MutationTierState, len(w.paths))
	for path, state := range w.paths {
		copyPaths[path] = state
	}
	return copyPaths
}
