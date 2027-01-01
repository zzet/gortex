//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
)

// Regression tests for the 2027-01-01 daemon-stop incident: `gortex daemon
// stop` hung in watcher_stop because a claimed watcher callback launched a
// whole-graph resolution under context.Background() after stop began, and
// Watcher.Stop waits unbounded for that claimed work. The fixes thread the
// watcher stop context into the full-resolve paths (A) and refuse to launch
// or consume a full retry once stopping (D). The resolver's own per-chunk
// context abort is covered in internal/resolver; these tests cover the
// indexer/watcher wiring that was missing.

// A watcher stamps its stop context onto its indexer at construction, and
// once that context is canceled (the first step of Watcher.Stop) resolveAll
// refuses instead of launching an uncancellable whole-graph pass. Before
// cancellation the same call runs normally.
func TestWatcherStopContextRefusesResolveAll(t *testing.T) {
	store := openCancelAfterResolveStore(t)
	dir := cancelAfterResolveFixture(t)
	idx := newCancelAfterResolveIndexer(t, store, zap.NewNop())
	_, err := idx.IndexCtx(context.Background(), dir)
	require.NoError(t, err)

	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, zap.NewNop())
	require.NoError(t, err)
	require.True(t, idx.stopContext() == w.stopCtx, "NewWatcher must stamp its stop context on the indexer")
	require.False(t, idx.stopping())
	require.NoError(t, idx.resolveAll(), "resolveAll must run normally while not stopping")

	w.cancelStop() // the cancel Watcher.Stop performs before its unbounded waits

	require.True(t, idx.stopping())
	require.ErrorIs(t, idx.resolveAll(), context.Canceled,
		"resolveAll must refuse to launch once the watcher is stopping")
}

// D at the take site: standalone catch-up planning must not consume the
// queued full retry while stopping — it stays queued for a later pass. The
// control case (not stopping) consumes it as before.
func TestStandaloneCatchupLeavesFullRetryQueuedWhenStopping(t *testing.T) {
	idx := newCancelAfterResolveIndexer(t, openCancelAfterResolveStore(t), zap.NewNop())
	idx.recordPendingResolutionRetry([]string{"repo/a.go"}, true, DerivedInvalidationPlan{})

	stopCtx, cancel := context.WithCancel(context.Background())
	idx.setStopContext(stopCtx)
	cancel()

	_ = idx.startStandaloneCatchup(&catchupWork{
		result: &IndexResult{},
		batch:  &reparsePendingEnrichmentBatch{},
	})
	require.True(t, idx.hasPendingResolutionRetry(),
		"a stopping indexer must leave the queued full retry in place")

	control := newCancelAfterResolveIndexer(t, openCancelAfterResolveStore(t), zap.NewNop())
	control.recordPendingResolutionRetry([]string{"repo/a.go"}, true, DerivedInvalidationPlan{})
	_ = control.startStandaloneCatchup(&catchupWork{
		result: &IndexResult{},
		batch:  &reparsePendingEnrichmentBatch{},
	})
	require.False(t, control.hasPendingResolutionRetry(),
		"a live indexer must still consume the queued retry")
}

// A: stopping the MultiWatcher cancels the context the MultiIndexer's
// whole-graph master pass runs under, and runMasterResolve then refuses to
// launch instead of running uncancellable.
func TestMultiWatcherStopCancelsMasterResolveContext(t *testing.T) {
	mi := newEmptyMultiIndexer(t, openCancelAfterResolveStore(t))
	mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, mi.stopContext().Err(), "master passes must start live")

	require.NoError(t, mw.Stop())
	require.ErrorIs(t, mi.stopContext().Err(), context.Canceled)
	require.ErrorIs(t, mi.runMasterResolve(nil, false), context.Canceled,
		"runMasterResolve must refuse to launch after the MultiWatcher stopped")
}

// Concurrent first use after an indexer replacement must not race the stop
// context stamp: currentMutationIndexer runs on watcher callbacks and on
// concurrent read paths (relation certificates), so the first lookup of a
// replacement indexer need not take a common mutation lane. This is the
// race the PR #3738 race run reported at watcher.go's stamp; run under
// -race it must stay silent, and every caller must observe the context.
func TestCurrentMutationIndexerConcurrentFirstUseAfterReplace(t *testing.T) {
	original := newCancelAfterResolveIndexer(t, openCancelAfterResolveStore(t), zap.NewNop())
	w, err := NewWatcher(original, config.WatchConfig{Enabled: true, DebounceMs: 5}, zap.NewNop())
	require.NoError(t, err)

	replacement := newCancelAfterResolveIndexer(t, openCancelAfterResolveStore(t), zap.NewNop())
	w.currentIndexer = func() *Indexer { return replacement }

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				got := w.currentMutationIndexer()
				if got != replacement {
					t.Errorf("currentMutationIndexer = %p, want replacement %p", got, replacement)
					return
				}
				if got.stopContext() != w.stopCtx {
					t.Error("replacement indexer did not observe the watcher stop context")
					return
				}
				_ = got.stopping()
			}
		}()
	}
	wg.Wait()
}
