//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/thirdparty/fswatcher"
)

type startupTestBackend struct {
	fswatcher.Watcher
	watch  func(context.Context) error
	closed atomic.Bool
}

func (b *startupTestBackend) Watch(ctx context.Context) error {
	return b.watch(ctx)
}

func (b *startupTestBackend) Close() { b.closed.Store(true) }

// TestWatcherStart_ReadyTimeoutFallsBackToPoller drives Start with a backend
// that never signals ready. Start must succeed with the adaptive poller as the
// repo's update mechanism and a degraded reason an operator can see, instead
// of failing and leaving the repo with no fsnotify and no poller.
func TestWatcherStart_ReadyTimeoutFallsBackToPoller(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.go")
	writeTestFile(t, path, "package main\n\nfunc Before() {}\n")

	g := graph.New()
	idx := newTestIndexer(g)
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	future := time.Now().Add(2 * time.Second)

	synctest.Test(t, func(t *testing.T) {
		// Enabled: false proves the poller is started because fsnotify is gone,
		// not because the repo opted into the belt-and-braces poller.
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
		require.NoError(t, err)
		backend := &startupTestBackend{watch: func(ctx context.Context) error {
			// Return a real error only after Start has selected the timeout.
			<-ctx.Done()
			return errors.New("native startup failed after cancellation")
		}}
		w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) { return backend, nil }
		w.backendReadyTimeout = 50 * time.Millisecond
		var pushed []string
		w.OnDegraded(func(reason string) { pushed = append(pushed, reason) })

		require.NoError(t, w.Start([]string{dir}),
			"a backend that never becomes ready must degrade, not fail Start")
		synctest.Wait()

		require.NotNil(t, w.poller, "the adaptive poller must cover a backend that never became ready")
		assert.True(t, w.degradedNoFsnotify)
		assert.Nil(t, w.fsw, "the half-started backend must be dropped")
		assert.True(t, backend.closed.Load(), "the half-started backend must be closed")

		reason := w.DegradedReason()
		assert.True(t, strings.Contains(reason, "did not become ready within 50ms"),
			"DegradedReason = %q, want it to name the readiness timeout", reason)
		assert.True(t, strings.Contains(reason, "adaptive poller"),
			"DegradedReason = %q, want it to say the poller is covering", reason)
		assert.Equal(t, []string{reason}, pushed, "the degraded callback must fire once with the reason")

		// The poller is the live update mechanism: one cycle picks up an edit.
		writeTestFile(t, path, "package main\n\nfunc After() {}\n")
		require.NoError(t, os.Chtimes(path, future, future))
		w.poller.poll()
		assert.Empty(t, g.FindNodesByName("Before"))
		assert.NotEmpty(t, g.FindNodesByName("After"))

		done := make(chan struct{})
		go func() {
			_ = w.Stop()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop deadlocked after the readiness-timeout fallback")
		}
	})
}

func TestWatcherStart_EarlyNativeErrorOwnsOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{name: "hard error", err: errors.New("native startup failed")},
		{name: "descriptor exhaustion", err: syscall.EMFILE, reason: "open-file limit reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			idx := newTestIndexer(graph.New())
			synctest.Test(t, func(t *testing.T) {
				w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
				require.NoError(t, err)
				backend := &startupTestBackend{watch: func(context.Context) error { return tc.err }}
				w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) { return backend, nil }
				var pushed []string
				w.OnDegraded(func(reason string) { pushed = append(pushed, reason) })

				err = w.Start([]string{dir})
				synctest.Wait()
				if tc.reason == "" {
					require.ErrorIs(t, err, tc.err)
					require.Nil(t, w.poller)
					require.Empty(t, pushed)
					require.Empty(t, w.DegradedReason())
					return
				}
				require.NoError(t, err)
				require.NoError(t, w.Stop())
				require.NotNil(t, w.poller)
				reason := w.DegradedReason()
				require.Contains(t, reason, tc.reason)
				require.Equal(t, []string{reason}, pushed)
			})
		})
	}
}
