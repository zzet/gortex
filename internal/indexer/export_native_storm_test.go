//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"time"
)

// ArmNativeStormDeadlineForTest uses the standalone watcher's existing
// batch fault seam. Once released, it delegates to the ordinary non-forced
// repository-coordinated batch without swapping the callback concurrently.
func ArmNativeStormDeadlineForTest(w *Watcher, onFailure func([]string), released func() bool) {
	w.mutationRetryDelayFn = func(int) time.Duration { return 20 * time.Millisecond }
	w.batchReindex = func(paths []string) (*IndexResult, error) {
		if !released() {
			onFailure(paths)
			return nil, context.DeadlineExceeded
		}
		result, _, err := w.reindexMutationPaths(paths, false, w.mutationTierFrontier(paths))
		return result, err
	}
}
