package mcp

import (
	"sync/atomic"

	"github.com/zzet/gortex/internal/indexer"
)

// The real watcher freshness callback places canonical publication after the
// leaf and the decorator's initial check, without replacing graph/source rows.
type checkedPendingTierWatcher struct {
	mutationTestWatcher
	armed   atomic.Bool
	observe func()
}

func (w *checkedPendingTierWatcher) TierPaths() map[string]indexer.MutationTierState {
	if w.armed.CompareAndSwap(true, false) {
		w.observe()
	}
	return nil
}
