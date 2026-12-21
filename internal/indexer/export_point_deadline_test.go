//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"time"
)

// ArmPointDeadlineWatcherForTest uses only the explicit point admission path.
// The failure hook is removed by the retry scheduler before it publishes the
// next timer. The caller must admit one path and must not start native watching.
func ArmPointDeadlineWatcherForTest(w *Watcher, onFailure func(string, uint64), released func() bool) {
	w.degradedNoFsnotify = true
	w.pointMutationPatch = func(path string, _ ChangeKind, generation uint64) error {
		onFailure(path, generation)
		return context.DeadlineExceeded
	}
	w.mutationRetryDelayFn = func(int) time.Duration {
		if released() {
			w.pointMutationPatch = nil
		}
		return 10 * time.Millisecond
	}
}
