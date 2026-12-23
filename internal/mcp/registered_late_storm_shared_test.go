package mcp

import (
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/indexer"
)

// Pause an already-delivered real OS event at the existing synchronous source
// callback. The normal invalidation callback and real native admission still
// run, unchanged, when released. No queue membership or sentinel is fabricated.
type registeredLateStormWatcher struct {
	*indexer.Watcher
	eventPath string
	hold      atomic.Bool
	holdOnce  sync.Once
	entered   chan struct{}
	release   chan struct{}
	armed     atomic.Bool
	observe   func()
}

func (w *registeredLateStormWatcher) OnSourceEvent(cb func(string)) {
	w.Watcher.OnSourceEvent(w.sourceEventCallback(cb))
}

func (w *registeredLateStormWatcher) sourceEventCallback(cb func(string)) func(string) {
	return func(path string) {
		if path == w.eventPath && w.hold.CompareAndSwap(true, false) {
			close(w.entered)
			<-w.release
		}
		cb(path)
	}
}

func (w *registeredLateStormWatcher) TierPaths() map[string]indexer.MutationTierState {
	if w.armed.CompareAndSwap(true, false) {
		w.observe()
	}
	return w.Watcher.TierPaths()
}

// This same callback is installed by OnSourceEvent; repeated arm requests must
// not reuse the one-shot entered/release handshake for a later native event.
func (w *registeredLateStormWatcher) holdNextSourceEvent() {
	w.holdOnce.Do(func() { w.hold.Store(true) })
}
