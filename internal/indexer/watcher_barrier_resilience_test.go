package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/thirdparty/fswatcher"
)

type controllableBackend struct {
	fswatcher.Watcher
	events  chan fswatcher.WatchEvent
	dropped chan fswatcher.WatchEvent
	watch   func(context.Context) error
	closed  atomic.Bool
}

func newControllableBackend(watch func(context.Context) error) *controllableBackend {
	return &controllableBackend{
		events:  make(chan fswatcher.WatchEvent, 32),
		dropped: make(chan fswatcher.WatchEvent, 8),
		watch:   watch,
	}
}

func (b *controllableBackend) Watch(ctx context.Context) error {
	return b.watch(ctx)
}
func (b *controllableBackend) Events() <-chan fswatcher.WatchEvent  { return b.events }
func (b *controllableBackend) Dropped() <-chan fswatcher.WatchEvent { return b.dropped }
func (b *controllableBackend) IsRunning() bool                      { return !b.closed.Load() }
func (b *controllableBackend) Close()                               { b.closed.Store(true) }

// TestAdaptiveStartupBarrierTimeoutScaling pins the load-adaptive startup
// barrier budget when GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT is unset, and
// verifies that an explicit override always wins.
func TestAdaptiveStartupBarrierTimeoutScaling(t *testing.T) {
	assert.Equal(t, defaultStartupBarrierTimeout, adaptiveStartupBarrierTimeout(1, 0))
	assert.Equal(t, defaultStartupBarrierTimeout, adaptiveStartupBarrierTimeout(0, 100))

	// 22 concurrently watched repos (the #2412 report) scale up close to 60s.
	d22 := adaptiveStartupBarrierTimeout(22, 0)
	assert.GreaterOrEqual(t, d22, 45*time.Second)
	assert.LessOrEqual(t, d22, maxAdaptiveStartupBarrierTimeout)

	// Very large peer or file counts saturate cleanly at the 60s cap.
	assert.Equal(t, maxAdaptiveStartupBarrierTimeout, adaptiveStartupBarrierTimeout(100, 0))
	assert.Equal(t, maxAdaptiveStartupBarrierTimeout, adaptiveStartupBarrierTimeout(1, 100_000))

	// Explicit env override takes precedence over adaptive scaling.
	idx := newTestIndexer(graph.New())
	w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	w.setStartupPeerCount(22)
	assert.Equal(t, d22, w.effectiveBackendReadyTimeout())

	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "42s")
	assert.Equal(t, 42*time.Second, w.effectiveBackendReadyTimeout())
	assert.Equal(t, 42*time.Second, w.effectiveMarkerBarrierTimeout())
}

// TestWatcherStart_RetriesReadyTimeoutBeforePollerFallback proves that a
// transient startup readiness timeout retries before dropping to the adaptive
// poller: attempt 1 times out, attempt 2 becomes ready and comes up live.
func TestWatcherStart_RetriesReadyTimeoutBeforePollerFallback(t *testing.T) {
	dir := canonicalTempRoot(t)
	writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc Initial() {}\n")

	g := graph.New()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := New(g, registry, config.Default().Index, zap.NewNop())
	idx.search = search.NewNull()
	_, err := idx.Index(dir)
	require.NoError(t, err)

	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)

	var attempts atomic.Int32
	w.backendReadyTimeout = 50 * time.Millisecond
	w.newBackend = func(opts ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
		n := attempts.Add(1)
		if n == 1 {
			return newControllableBackend(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}
		return fswatcher.New(opts...)
	}

	require.NoError(t, w.Start([]string{dir}))
	t.Cleanup(func() { _ = w.Stop() })

	assert.GreaterOrEqual(t, attempts.Load(), int32(2), "Start must retry after initial readiness timeout")
	assert.False(t, w.degradedNoFsnotify, "watcher must come up live after retry succeeds")
	assert.Empty(t, w.DegradedReason(), "recovered startup must not remain degraded")
	assert.Nil(t, w.poller, "fallback poller must not start when live retry succeeds with Enabled=false")
	st := w.WatchStatus()
	assert.Equal(t, WatchModeLive, st.Mode)
	assert.False(t, st.PollerFallback)
}

// TestWatcherStart_ReadyTimeoutHonorsStartupBarrierEnv proves that
// GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT governs Start's backend readiness wait
// (not only Darwin's marker barrier).
func TestWatcherStart_ReadyTimeoutHonorsStartupBarrierEnv(t *testing.T) {
	dir := t.TempDir()
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)

	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "2s")

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false}, zap.NewNop())
		require.NoError(t, err)
		backend := newControllableBackend(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) { return backend, nil }

		require.NoError(t, w.Start([]string{dir}))
		t.Cleanup(func() { _ = w.Stop() })

		reason := w.DegradedReason()
		assert.Contains(t, reason, "did not become ready within 2s",
			"GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT must govern the backend readiness timeout")
	})
}

// TestWatcherStart_BackgroundRetryPromotesFromPollerToLive proves that when
// Start falls back to the adaptive poller, the watcher retries live watching in
// the background, promotes back to live once the backend succeeds, stops the
// fallback poller, reconciles edits missed during fallback, clears WatchStatus
// and DegradedReason, and processes subsequent live file edits.
func TestWatcherStart_BackgroundRetryPromotesFromPollerToLive(t *testing.T) {
	dir := canonicalTempRoot(t)
	filePath := filepath.Join(dir, "main.go")
	writeTestFile(t, filePath, "package sample\n\nfunc Before() {}\n")

	g := graph.New()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := New(g, registry, config.Default().Index, zap.NewNop())
	idx.search = search.NewNull()
	_, err := idx.Index(dir)
	require.NoError(t, err)

	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)

	var allowLive atomic.Bool
	w.backendReadyTimeout = 30 * time.Millisecond
	w.nativeRetryInitialDelay = 20 * time.Millisecond
	w.nativeRetryMaxDelay = 40 * time.Millisecond
	w.newBackend = func(opts ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
		if !allowLive.Load() {
			return newControllableBackend(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}
		return fswatcher.New(opts...)
	}

	require.NoError(t, w.Start([]string{dir}))
	t.Cleanup(func() { _ = w.Stop() })

	st := w.WatchStatus()
	require.Equal(t, WatchModePoller, st.Mode)
	require.True(t, st.PollerFallback)
	require.NotEmpty(t, st.Reason)
	require.NotEmpty(t, w.DegradedReason())

	// Make an edit while on poller fallback (without waiting for the 15s poller
	// tick). Promotion must reconcile it automatically so nothing is missed in
	// the handoff window.
	future := time.Now().Add(2 * time.Second)
	writeTestFile(t, filePath, "package sample\n\nfunc DuringFallback() {}\n")
	require.NoError(t, os.Chtimes(filePath, future, future))

	// Allow the backend to succeed on background retry.
	allowLive.Store(true)

	require.Eventually(t, func() bool {
		cur := w.WatchStatus()
		return cur.Mode == WatchModeLive && !cur.PollerFallback && w.DegradedReason() == ""
	}, 5*time.Second, 20*time.Millisecond, "background retry must promote watcher back to live and clear fallback state")

	w.backendMu.Lock()
	pollerAfter := w.poller
	w.backendMu.Unlock()
	assert.Nil(t, pollerAfter, "fallback poller must be stopped and detached after promotion when Enabled=false")

	require.Eventually(t, func() bool {
		return len(g.FindNodesByName("DuringFallback")) > 0
	}, 5*time.Second, 25*time.Millisecond, "promotion must reconcile edits missed during fallback")

	// Subsequent live edits flow through the promoted native backend.
	writeTestFile(t, filePath, "package sample\n\nfunc AfterPromotion() {}\n")
	require.Eventually(t, func() bool {
		return len(g.FindNodesByName("AfterPromotion")) > 0
	}, 5*time.Second, 25*time.Millisecond, "promoted live watcher must process real filesystem edits")
}

// TestWatcherStart_BackgroundRetryKeepsOptInPollerWhenEnabled verifies that a
// repo with WatchConfig.Enabled=true keeps its belt-and-braces poller running
// after promoting back to live native watching.
func TestWatcherStart_BackgroundRetryKeepsOptInPollerWhenEnabled(t *testing.T) {
	dir := canonicalTempRoot(t)
	writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc Before() {}\n")

	g := graph.New()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := New(g, registry, config.Default().Index, zap.NewNop())
	idx.search = search.NewNull()
	_, err := idx.Index(dir)
	require.NoError(t, err)

	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)

	var allowLive atomic.Bool
	w.backendReadyTimeout = 30 * time.Millisecond
	w.nativeRetryInitialDelay = 20 * time.Millisecond
	w.nativeRetryMaxDelay = 40 * time.Millisecond
	w.newBackend = func(opts ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
		if !allowLive.Load() {
			return newControllableBackend(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}
		return fswatcher.New(opts...)
	}

	require.NoError(t, w.Start([]string{dir}))
	t.Cleanup(func() { _ = w.Stop() })
	require.True(t, w.WatchStatus().PollerFallback)

	allowLive.Store(true)
	require.Eventually(t, func() bool {
		return !w.WatchStatus().PollerFallback
	}, 5*time.Second, 20*time.Millisecond)

	w.backendMu.Lock()
	pollerAfter := w.poller
	w.backendMu.Unlock()
	assert.NotNil(t, pollerAfter, "opt-in belt-and-braces poller must remain active after promotion")
}

// TestWatcherStart_BackgroundRetryBackoffCapAndStopDuringRetry uses synctest's
// virtual clock to verify the full production exponential backoff schedule
// (30s -> 1m -> 2m -> 4m -> 8m -> 10m cap) with zero wall-clock sleep, and
// confirms Stop aborts both a pending retry timer and an in-flight retry attempt
// cleanly without leaking goroutines.
func TestWatcherStart_BackgroundRetryBackoffCapAndStopDuringRetry(t *testing.T) {
	dir := t.TempDir()
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false}, zap.NewNop())
		require.NoError(t, err)
		w.backendReadyTimeout = 50 * time.Millisecond
		w.backendReadyAttempts = 1
		w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			return newControllableBackend(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}

		var mu sync.Mutex
		var times []time.Time
		seen7 := make(chan struct{})
		w.nativeRetryHook = func(attempt int, err error) {
			require.Error(t, err)
			mu.Lock()
			times = append(times, time.Now())
			mu.Unlock()
			if attempt == 7 {
				close(seen7)
			}
		}

		startAt := time.Now()
		require.NoError(t, w.Start([]string{dir}))
		startFinishedAt := time.Now()
		assert.Equal(t, 50*time.Millisecond, startFinishedAt.Sub(startAt))

		// Advance virtual clock through 7 failed retry cycles.
		<-seen7
		synctest.Wait()

		st := w.WatchStatus()
		assert.Equal(t, WatchModePoller, st.Mode)
		assert.True(t, st.PollerFallback)
		assert.Equal(t, 7, st.RetryCount)
		assert.True(t, st.Retrying)
		assert.False(t, st.NextRetryAt.IsZero())

		// Verify exact backoff progression + 10m cap (each attempt also spends
		// 50ms in its readiness wait).
		wantDelays := []time.Duration{
			30 * time.Second,
			1 * time.Minute,
			2 * time.Minute,
			4 * time.Minute,
			8 * time.Minute,
			10 * time.Minute,
			10 * time.Minute,
		}
		mu.Lock()
		gotTimes := append([]time.Time(nil), times...)
		mu.Unlock()
		require.Len(t, gotTimes, len(wantDelays))
		prev := startFinishedAt
		for i, want := range wantDelays {
			// Each cycle = sleep(delay) + attempt(50ms).
			assert.Equal(t, want+50*time.Millisecond, gotTimes[i].Sub(prev), "retry %d spacing", i+1)
			prev = gotTimes[i]
		}

		// Stop while parked on the next 10m retry timer must return immediately
		// and leave zero leaked goroutines in the synctest bubble.
		stopStart := time.Now()
		require.NoError(t, w.Stop())
		assert.Zero(t, time.Since(stopStart), "Stop must interrupt pending retry timer immediately")
	})
}

// TestWatcherStopInterruptsInFlightPromotionAttempt verifies that calling Stop
// while a background live-watcher promotion attempt is actively blocked inside
// backend readiness cancels the attempt immediately and exits cleanly under -race.
func TestWatcherStopInterruptsInFlightPromotionAttempt(t *testing.T) {
	dir := t.TempDir()
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false}, zap.NewNop())
		require.NoError(t, err)
		w.backendReadyTimeout = 50 * time.Millisecond
		w.backendReadyAttempts = 1
		w.nativeRetryInitialDelay = 100 * time.Millisecond

		var attemptNum atomic.Int32
		inFlightEntered := make(chan struct{})
		var retryBackend *controllableBackend
		w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			n := attemptNum.Add(1)
			b := newControllableBackend(func(ctx context.Context) error {
				if n == 2 {
					close(inFlightEntered)
				}
				<-ctx.Done()
				return ctx.Err()
			})
			if n == 2 {
				retryBackend = b
			}
			return b, nil
		}

		require.NoError(t, w.Start([]string{dir}))
		// Wait until background retry attempt #1 is actively blocked in Watch.
		<-inFlightEntered
		require.NoError(t, w.Stop())
		assert.True(t, retryBackend.closed.Load(), "in-flight promotion backend must be closed on Stop")
	})
}

// TestMultiWatcher_PartialFallbackReportsRecoversAndUntracks verifies that in a
// multi-repo fleet where one repo falls back to the poller and another is live:
//   - RepoWatchStatuses accurately separates poller fallback from live repos,
//   - background promotion clears the fallen-back repo to live,
//   - RemoveRepo while a repo is in poller fallback with a pending retry cleans
//     up cleanly under -race without affecting sibling repos.
func TestMultiWatcher_PartialFallbackReportsRecoversAndUntracks(t *testing.T) {
	mw, _, _, _ := setupMultiWatcherTest(t)

	var allowRepoA atomic.Bool
	mw.mu.Lock()
	wa := mw.watchers["repo-a"]
	wa.backendReadyTimeout = 30 * time.Millisecond
	wa.nativeRetryInitialDelay = 25 * time.Millisecond
	wa.nativeRetryMaxDelay = 50 * time.Millisecond
	wa.newBackend = func(opts ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
		if !allowRepoA.Load() {
			return newControllableBackend(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}
		return fswatcher.New(opts...)
	}
	mw.mu.Unlock()

	require.NoError(t, mw.Start())
	t.Cleanup(func() { _ = mw.Stop() })

	statuses := mw.RepoWatchStatuses()
	require.Len(t, statuses, 2)
	assert.Equal(t, WatchModePoller, statuses["repo-a"].Mode)
	assert.True(t, statuses["repo-a"].PollerFallback)
	assert.NotEmpty(t, statuses["repo-a"].Reason)
	assert.Equal(t, WatchModeLive, statuses["repo-b"].Mode)
	assert.False(t, statuses["repo-b"].PollerFallback)
	assert.Contains(t, mw.DegradedReason(), "repo-a")

	// Promote repo-a back to live watching.
	allowRepoA.Store(true)
	require.Eventually(t, func() bool {
		st := mw.RepoWatchStatuses()
		return st["repo-a"].Mode == WatchModeLive && !st["repo-a"].PollerFallback && mw.DegradedReason() == ""
	}, 5*time.Second, 20*time.Millisecond, "repo-a must promote to live and clear MultiWatcher degradation")

	// Also verify RemoveRepo during an active poller fallback + pending retry
	// does not race, hang, or disturb repo-b.
	mw2, _, _, _ := setupMultiWatcherTest(t)
	mw2.mu.Lock()
	wa2 := mw2.watchers["repo-a"]
	wa2.backendReadyTimeout = 20 * time.Millisecond
	wa2.backendReadyAttempts = 1
	wa2.nativeRetryInitialDelay = 10 * time.Second
	wa2.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
		return newControllableBackend(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}), nil
	}
	mw2.mu.Unlock()

	require.NoError(t, mw2.Start())
	t.Cleanup(func() { _ = mw2.Stop() })
	require.True(t, mw2.RepoWatchStatuses()["repo-a"].PollerFallback)

	require.NoError(t, mw2.RemoveRepo("repo-a"))
	afterRemove := mw2.RepoWatchStatuses()
	_, exists := afterRemove["repo-a"]
	assert.False(t, exists, "removed repo must disappear from RepoWatchStatuses")
	assert.Equal(t, WatchModeLive, afterRemove["repo-b"].Mode)
}

// TestWatcherStartDegradesWithPollerEvenWhenOptInDisabled guards the regression
// where Darwin's incomplete startup barrier reported "(the adaptive poller
// covers ongoing changes)" without actually starting w.poller when Enabled=false.
func TestWatcherStartDegradesWithPollerEvenWhenOptInDisabled(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the startup marker barrier is Darwin-specific")
	}
	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "1ns")
	dir := canonicalTempRoot(t)
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc Value() {}\n")

	w := newBarrierTestWatcher(t, dir, config.WatchConfig{Enabled: false, DebounceMs: 1})
	require.NoError(t, w.Start([]string{dir}))
	t.Cleanup(func() { _ = w.Stop() })

	require.NotEmpty(t, w.DegradedReason())
	w.backendMu.Lock()
	poller := w.poller
	w.backendMu.Unlock()
	require.NotNil(t, poller, "adaptive poller must start on incomplete Darwin barrier even with Enabled=false")
}

// TestWatcherStartCompletesUnderRawVarFoldersTempDir verifies real Darwin
// startup on an unresolved t.TempDir() path under /var/folders/... (symlinked
// to /private/var/folders/...).
func TestWatcherStartCompletesUnderRawVarFoldersTempDir(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin /var/folders symlink check")
	}
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc Value() {}\n")

	w := newBarrierTestWatcher(t, dir, config.WatchConfig{Enabled: false, DebounceMs: 5})
	require.NoError(t, w.Start([]string{dir}))
	t.Cleanup(func() { _ = w.Stop() })

	assert.Empty(t, w.DegradedReason(), "raw /var/folders root must complete startup barrier cleanly")
	assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)

	writeTestFile(t, filepath.Join(dir, "added.go"), "package sample\n\nfunc AddedInVarFolders() {}\n")
	require.Eventually(t, func() bool {
		return len(w.indexer.graph.FindNodesByName("AddedInVarFolders")) > 0
	}, 5*time.Second, 25*time.Millisecond, "live edit under raw /var/folders root must be indexed")
}

// TestWatcherInitialReplayMarkerMatchesSymlinkedVarFoldersRoot reproduces the
// macOS /var/folders (and general symlink) barrier mismatch: when Start's root
// is non-canonical (e.g. /var/folders/... or a symlink) while FSEvents emits
// the resolved /private/var/... path and indexer.rootPath is canonical or
// empty, the barrier must still match its own marker.
func TestWatcherInitialReplayMarkerMatchesSymlinkedVarFoldersRoot(t *testing.T) {
	realDir := canonicalTempRoot(t)
	linkParent := canonicalTempRoot(t)
	symlinkRoot := filepath.Join(linkParent, "repo-link")
	require.NoError(t, os.Symlink(realDir, symlinkRoot))

	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(realDir)

	w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1}, zap.NewNop())
	require.NoError(t, err)
	fake := newStartupBarrierFakeWatcher()
	w.fsw = fake
	w.initialReplayProbeWritten = func(marker string) {
		resolvedMarker := filepath.Join(realDir, filepath.Base(marker))
		fake.events <- fswatcher.WatchEvent{
			Path:  resolvedMarker,
			Types: []fswatcher.EventType{fswatcher.EventCreate, fswatcher.EventRemove},
		}
	}

	err = w.reconcileInitialReplayThroughMarkers([]string{symlinkRoot}, 200*time.Millisecond)
	require.NoError(t, err, "startup marker barrier must match its own probe across symlinked/resolved paths")
}

// TestWatcherInitialReplayMarkerReprobesDelayedStream verifies that if the
// first probe marker is missed during FSEvents stream startup turbulence, the
// barrier periodically re-probes and succeeds without waiting out the full
// timeout.
func TestWatcherInitialReplayMarkerReprobesDelayedStream(t *testing.T) {
	dir := canonicalTempRoot(t)
	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(dir)

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1}, zap.NewNop())
		require.NoError(t, err)
		fake := newStartupBarrierFakeWatcher()
		w.fsw = fake

		var probes atomic.Int32
		w.initialReplayProbeWritten = func(marker string) {
			if probes.Add(1) == 1 {
				// Simulate the first probe racing FSEvents registration and getting lost.
				return
			}
			// Deliver the re-probe immediately.
			fake.events <- fswatcher.WatchEvent{
				Path:  marker,
				Types: []fswatcher.EventType{fswatcher.EventCreate, fswatcher.EventRemove},
			}
		}

		start := time.Now()
		require.NoError(t, w.reconcileInitialReplayThroughMarkers([]string{dir}, 5*time.Second))
		assert.Equal(t, int32(2), probes.Load(), "barrier must re-probe when first marker does not arrive")
		assert.Less(t, time.Since(start), 2*time.Second, "barrier must complete on re-probe well before full timeout")
	})
}

// TestWatcherInitialReplayMarkerSkipsSymlinkedGitDir proves that a symlinked
// .git directory pointing outside the watched root is skipped (via os.Lstat)
// so the startup probe stays inside the watched tree.
func TestWatcherInitialReplayMarkerSkipsSymlinkedGitDir(t *testing.T) {
	dir := canonicalTempRoot(t)
	outsideGit := canonicalTempRoot(t)
	require.NoError(t, os.Symlink(outsideGit, filepath.Join(dir, ".git")))

	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(dir)
	w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1}, zap.NewNop())
	require.NoError(t, err)
	fake := newStartupBarrierFakeWatcher()
	w.fsw = fake

	var markerDir string
	w.initialReplayProbeWritten = func(marker string) {
		markerDir = filepath.Dir(marker)
		fake.events <- fswatcher.WatchEvent{
			Path:  marker,
			Types: []fswatcher.EventType{fswatcher.EventCreate},
		}
	}

	require.NoError(t, w.reconcileInitialReplayThroughMarkers([]string{dir}, time.Second))
	assert.Equal(t, filepath.Clean(dir), filepath.Clean(markerDir),
		"symlinked .git dir must be skipped so marker stays inside watched root")
}

// TestConfirmBackendWatchActiveMatchesProbeAndBuffersEvents tests the
// non-Darwin confirmation helper directly (cross-platform): it matches probes
// by unique basename even across symlinked paths, preserves real events that
// arrive during confirmation, and times out cleanly without closing w.done.
func TestConfirmBackendWatchActiveMatchesProbeAndBuffersEvents(t *testing.T) {
	dir := canonicalTempRoot(t)
	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(dir)

	t.Run("matches_probe_and_preserves_events", func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1}, zap.NewNop())
		require.NoError(t, err)
		fake := newStartupBarrierFakeWatcher()

		// Watch for the probe file on disk and emit both a real event and the
		// probe event under a differently prefixed symlink path.
		stopPoll := make(chan struct{})
		defer close(stopPoll)
		go func() {
			for {
				select {
				case <-stopPoll:
					return
				default:
				}
				entries, _ := os.ReadDir(dir)
				for _, e := range entries {
					if isProbeMarkerPath(e.Name()) {
						fake.events <- fswatcher.WatchEvent{
							Path:  filepath.Join(dir, "main.go"),
							Types: []fswatcher.EventType{fswatcher.EventMod},
						}
						fake.events <- fswatcher.WatchEvent{
							Path:  filepath.Join("/other/symlink/prefix", e.Name()),
							Types: []fswatcher.EventType{fswatcher.EventCreate},
						}
						return
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()

		buffered, overflow, err := w.confirmBackendWatchActive(fake, []string{dir}, time.Second)
		require.NoError(t, err)
		assert.False(t, overflow)
		require.Len(t, buffered, 1)
		assert.Equal(t, filepath.Join(dir, "main.go"), buffered[0].Path)
	})

	t.Run("timeout_leaves_watcher_done_open", func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1}, zap.NewNop())
		require.NoError(t, err)
		fake := newStartupBarrierFakeWatcher()

		_, _, err = w.confirmBackendWatchActive(fake, []string{dir}, 60*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not activate within")
		select {
		case <-w.done:
			t.Fatal("confirmBackendWatchActive timeout must not close w.done")
		default:
		}
	})
}

// TestWatcherExcludeFilterNormalizesResolvedDarwinPath proves that when the
// indexer root is under /var/folders/... and FSEvents delivers /private/var/folders/...,
// anchored exclude patterns still match instead of getting a "../../../../private/..." rel path.
func TestWatcherExcludeFilterNormalizesResolvedDarwinPath(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin /private/var symlink normalization")
	}
	root := "/var/folders/ab/cd/T/myrepo"
	w, err := NewWatcher(&Indexer{rootPath: root}, config.WatchConfig{
		Paths:   []string{root},
		Exclude: append([]string{"/generated/"}, excludes.Builtin...),
	}, zap.NewNop())
	require.NoError(t, err)
	filter := &watcherExcludeFilter{w: w}

	assert.False(t, filter.ShouldInclude("/private/var/folders/ab/cd/T/myrepo/generated/file.go"),
		"anchored exclude must still filter resolved /private/var event paths")
	assert.True(t, filter.ShouldInclude("/private/var/folders/ab/cd/T/myrepo/pkg/app.go"),
		"normal source file under resolved /private/var must be included")
	assert.True(t, filter.ShouldSkipDir("/private/var/folders/ab/cd/T/myrepo/generated"),
		"ShouldSkipDir must also normalize resolved /private/var paths")
}
