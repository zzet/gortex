package mcp

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

type mutationTestWatcher struct {
	reject      bool
	scheduleErr error
	scheduled   *atomic.Int64
	done        <-chan indexer.MutationResult
	generation  uint64
}

func (mutationTestWatcher) History() []indexer.GraphChangeEvent { return nil }
func (mutationTestWatcher) HistorySince(time.Time) []indexer.GraphChangeEvent {
	return nil
}
func (mutationTestWatcher) OnSymbolChange(indexer.SymbolChangeCallback) {}
func (w mutationTestWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.scheduled != nil {
		w.scheduled.Add(1)
	}
	if w.scheduleErr != nil {
		return nil, w.scheduleErr
	}
	if w.reject {
		return nil, nil
	}
	generation := w.generation
	if generation == 0 {
		generation = 1
	}
	done := w.done
	if done == nil {
		completed := make(chan indexer.MutationResult, 1)
		completed <- indexer.MutationResult{
			RequestedGeneration: generation,
			AppliedGeneration:   generation,
			Reindexed:           true,
		}
		close(completed)
		done = completed
	}
	return &indexer.MutationTicket{Path: path, Generation: generation, Done: done}, nil
}

func mutationRefs(path string) int {
	path = pathkey.MutationKey(path)
	mutationPathLocks.Lock()
	defer mutationPathLocks.Unlock()
	if entry := mutationPathLocks.byPath[path]; entry != nil {
		return entry.refs
	}
	return 0
}

func waitForMutationRefs(t *testing.T, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mutationRefs(path) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("mutation refs for %q = %d, want %d", path, mutationRefs(path), want)
}
