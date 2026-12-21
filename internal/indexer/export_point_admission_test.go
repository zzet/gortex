//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"sync"
	"time"
)

// HoldPointAdmissionForTest fills the production watcher semaphore. The
// callback observes retries under the existing watcher lock after real
// admission timeouts. Neither the patch executor nor its result is replaced.
func HoldPointAdmissionForTest(w *Watcher, path string, onDeferred func(string, uint64)) func() {
	w.degradedNoFsnotify = true
	slots := w.mutationSlots()
	for range cap(slots) {
		slots <- struct{}{}
	}
	w.mutationAdmissionWaitFn = func() time.Duration { return time.Millisecond }
	w.mutationRetryDelayFn = func(int) time.Duration {
		onDeferred(path, w.pendingGeneration[path])
		return 10 * time.Millisecond
	}
	return sync.OnceFunc(func() {
		for range cap(slots) {
			<-slots
		}
	})
}
