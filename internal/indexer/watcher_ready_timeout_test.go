package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/thirdparty/fswatcher"
)

// neverReadyBackend is an fswatcher backend that runs but never closes the
// ready channel — the behaviour of a network or virtualised mount that
// slowWatchMount does not recognise.
type neverReadyBackend struct {
	fswatcher.Watcher
	closed atomic.Bool
}

func (b *neverReadyBackend) Watch(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (b *neverReadyBackend) Close() { b.closed.Store(true) }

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

	// Enabled: false proves the poller is started because fsnotify is gone,
	// not because the repo opted into the belt-and-braces poller.
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)
	backend := &neverReadyBackend{}
	w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) { return backend, nil }
	w.backendReadyTimeout = 50 * time.Millisecond
	var pushed []string
	w.OnDegraded(func(reason string) { pushed = append(pushed, reason) })

	require.NoError(t, w.Start([]string{dir}),
		"a backend that never becomes ready must degrade, not fail Start")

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
	future := time.Now().Add(2 * time.Second)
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
}
