package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gortexhq/fswatcher/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type controllableBackend struct {
	fswatcher.Watcher
	events        chan fswatcher.WatchEvent
	dropped       chan fswatcher.WatchEvent
	watch         func(context.Context) error
	closed        atomic.Bool
	partialEvents atomic.Int64
}

func newControllableBackend(watch func(context.Context) error) *controllableBackend {
	return &controllableBackend{
		events:  make(chan fswatcher.WatchEvent, 64),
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
func (b *controllableBackend) Stats() fswatcher.WatcherStats {
	return fswatcher.WatcherStats{EventsPartial: b.partialEvents.Load()}
}

// attachAutoProbeDelivery wires both Darwin marker and Linux confirmation probe
// hooks to emit the probe event immediately onto whichever controllableBackend
// is currently active, keeping fake-backend synctest tests fast and portable.
func attachAutoProbeDelivery(w *Watcher, active *atomic.Pointer[controllableBackend]) {
	emit := func(marker string) {
		if b := active.Load(); b != nil {
			b.events <- fswatcher.WatchEvent{
				Path:  marker,
				Types: []fswatcher.EventType{fswatcher.EventCreate, fswatcher.EventRemove},
			}
		}
	}
	w.initialReplayProbeWritten = emit
	w.confirmProbeWritten = emit
}

func noJitter(d time.Duration) time.Duration { return d }

// TestStartupAndPromotionBarrierTimeoutBudgets pins both halves of the timeout
// policy:
//   - Initial Start stays at a flat 5s default regardless of peer count or
//     repository file count so a degraded repo never extends startup beyond
//     main's 5s bound.
//   - Background live-watcher promotion scales by the promotion semaphore width
//     (2 in MultiWatcher, or custom semaphore capacity, or 1 standalone) plus
//     bounded large-tree file headroom — never inflating by total startup peer
//     count (e.g. 22 repos).
//   - Explicit GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT overrides both startup
//     and promotion verbatim.
func TestStartupAndPromotionBarrierTimeoutBudgets(t *testing.T) {
	assert.Equal(t, 5*time.Second, defaultStartupBarrierTimeout)
	assert.Equal(t, defaultStartupBarrierTimeout, adaptivePromotionBarrierTimeout(1, 0))
	assert.Equal(t, defaultStartupBarrierTimeout, adaptivePromotionBarrierTimeout(0, 100))

	// Semaphore width 2 (MultiWatcher default) adds one modest peer step (5.5s).
	assert.Equal(t, 5500*time.Millisecond, adaptivePromotionBarrierTimeout(defaultWatcherPromoteConcurrency, 0))
	// Large monorepos get bounded headroom during background promotion, never 60s.
	assert.Equal(t, 10*time.Second, adaptivePromotionBarrierTimeout(1, 50_000))
	assert.Equal(t, 10500*time.Millisecond, adaptivePromotionBarrierTimeout(defaultWatcherPromoteConcurrency, 50_000))
	assert.Equal(t, 15*time.Second, adaptivePromotionBarrierTimeout(1, 200_000))
	assert.Equal(t, 15500*time.Millisecond, adaptivePromotionBarrierTimeout(defaultWatcherPromoteConcurrency, 200_000))
	assert.Equal(t, maxAdaptiveStartupBarrierTimeout, adaptivePromotionBarrierTimeout(100, 0))

	// Standalone watcher with 50k indexed files:
	//   - initial Start stays flat 5s,
	//   - background promotion scales to 10s (concurrency 1 + 5s file bump).
	idx := newTestIndexer(graph.New())
	idx.mtimeMu.Lock()
	for i := range 50_000 {
		idx.fileMtimes[fmt.Sprintf("f%d.go", i)] = 1
	}
	idx.mtimeMu.Unlock()

	w, err := NewWatcher(idx, config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, w.startupBackendReadyTimeout(),
		"initial startup timeout must remain flat 5s even for large trees")
	assert.Equal(t, 5*time.Second, w.startupMarkerBarrierTimeout(),
		"initial startup marker barrier timeout must remain flat 5s")
	assert.Equal(t, 1, w.promotionPeerCount())
	assert.Equal(t, 10*time.Second, w.promotionBackendReadyTimeout())
	assert.Equal(t, 10*time.Second, w.promotionMarkerBarrierTimeout())

	// Attached to a MultiWatcher-sized promotion semaphore (cap 2): promotion
	// uses the semaphore width (2), NOT the number of tracked repos (e.g. 22).
	w.nativePromoteSem = make(chan struct{}, defaultWatcherPromoteConcurrency)
	assert.Equal(t, defaultWatcherPromoteConcurrency, w.promotionPeerCount())
	assert.Equal(t, 5*time.Second, w.startupBackendReadyTimeout())
	assert.Equal(t, 10500*time.Millisecond, w.promotionBackendReadyTimeout())

	// Custom semaphore capacity is respected dynamically.
	w.nativePromoteSem = make(chan struct{}, 4)
	assert.Equal(t, 4, w.promotionPeerCount())
	assert.Equal(t, 11500*time.Millisecond, w.promotionBackendReadyTimeout())

	// Explicit env override always wins over both flat startup and promotion scaling.
	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "42s")
	assert.Equal(t, 42*time.Second, w.startupBackendReadyTimeout())
	assert.Equal(t, 42*time.Second, w.startupMarkerBarrierTimeout())
	assert.Equal(t, 42*time.Second, w.promotionBackendReadyTimeout())
	assert.Equal(t, 42*time.Second, w.promotionMarkerBarrierTimeout())
}

// TestWatcherStart_FullWindowSingleAttemptAcrossPaths proves in synctest that
// initial Start gives a single full startup attempt (never halving the 5s
// window) across standalone Watcher.Start, MultiWatcher.Start, and
// MultiWatcher.AddRepoContext:
//   - a slow-but-healthy Linux repo taking 3.5s for ready + 2.5s for confirm
//     (6s total, matching main's 5s+5s window) succeeds on attempt 1 without
//     false poller fallback;
//   - a slow-but-healthy Darwin repo taking 4s for ready succeeds on attempt 1.
func TestWatcherStart_FullWindowSingleAttemptAcrossPaths(t *testing.T) {
	t.Run("standalone_linux_slow_healthy", func(t *testing.T) {
		dir := canonicalTempRoot(t)
		writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc SlowHealthy() {}\n")
		idx := newTestIndexer(graph.New())
		idx.SetRootPath(dir)

		synctest.Test(t, func(t *testing.T) {
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
			require.NoError(t, err)
			w.startupBarrierMode = startupBarrierProbeConfirm
			w.nativeRetryJitterFn = noJitter

			var attempts atomic.Int32
			var active atomic.Pointer[controllableBackend]
			var confirmStart time.Time
			w.confirmProbeWritten = func(probe string) {
				if confirmStart.IsZero() {
					confirmStart = time.Now()
				}
				if time.Since(confirmStart) >= 2500*time.Millisecond {
					if b := active.Load(); b != nil && b.IsRunning() {
						b.events <- fswatcher.WatchEvent{
							Path:  probe,
							Types: []fswatcher.EventType{fswatcher.EventCreate},
						}
					}
				}
			}
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				attempts.Add(1)
				b := newControllableBackend(func(ctx context.Context) error {
					select {
					case <-time.After(3500 * time.Millisecond):
						close(ready)
					case <-ctx.Done():
						return ctx.Err()
					}
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}

			require.NoError(t, w.Start([]string{dir}))
			t.Cleanup(func() { _ = w.Stop() })

			assert.Equal(t, int32(1), attempts.Load(), "Start must use one full startup attempt without splitting")
			assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)
			assert.False(t, w.WatchStatus().PollerFallback)
			assert.Empty(t, w.DegradedReason())
			assert.Nil(t, w.poller)
		})
	})

	t.Run("standalone_darwin_slow_healthy", func(t *testing.T) {
		dir := canonicalTempRoot(t)
		writeTestFile(t, filepath.Join(dir, "main.go"), "package sample\n\nfunc SlowDarwin() {}\n")
		idx := newTestIndexer(graph.New())
		idx.SetRootPath(dir)

		synctest.Test(t, func(t *testing.T) {
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
			require.NoError(t, err)
			w.startupBarrierMode = startupBarrierDarwinMarkers
			w.nativeRetryJitterFn = noJitter

			var attempts atomic.Int32
			var active atomic.Pointer[controllableBackend]
			attachAutoProbeDelivery(w, &active)
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				attempts.Add(1)
				b := newControllableBackend(func(ctx context.Context) error {
					select {
					case <-time.After(4 * time.Second):
						close(ready)
					case <-ctx.Done():
						return ctx.Err()
					}
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}

			require.NoError(t, w.Start([]string{dir}))
			t.Cleanup(func() { _ = w.Stop() })

			assert.Equal(t, int32(1), attempts.Load())
			assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)
			assert.Empty(t, w.DegradedReason())
		})
	})

	t.Run("multi_watcher_start_and_add_repo_context", func(t *testing.T) {
		base := canonicalTempRoot(t)
		repoADir := filepath.Join(base, "repo-a")
		repoBDir := filepath.Join(base, "repo-b")
		repoCDir := filepath.Join(base, "repo-c")
		for _, pair := range []struct{ dir, sym string }{
			{repoADir, "SymA"},
			{repoBDir, "SymB"},
			{repoCDir, "SymC"},
		} {
			require.NoError(t, os.MkdirAll(pair.dir, 0o755))
			writeTestFile(t, filepath.Join(pair.dir, "main.go"), "package p\n\nfunc "+pair.sym+"() {}\n")
		}

		g := graph.New()
		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		cm := newTestConfigManager(t)
		cm.Global().ReplaceRepos([]config.RepoEntry{
			{Path: repoADir, Name: "repo-a"},
			{Path: repoBDir, Name: "repo-b"},
		})
		mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
		_, err := mi.IndexAll()
		require.NoError(t, err)
		resC, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoCDir, Name: "repo-c"})
		require.NoError(t, err)

		synctest.Test(t, func(t *testing.T) {
			mw, err := NewMultiWatcher(mi, map[string]config.WatchConfig{
				"repo-a": {Enabled: false, DebounceMs: 10},
				"repo-b": {Enabled: false, DebounceMs: 10},
			}, zap.NewNop())
			require.NoError(t, err)

			wireSlowHealthy := func(w *Watcher, readyDelay time.Duration, attempts *atomic.Int32) {
				w.startupBarrierMode = startupBarrierProbeConfirm
				w.nativeRetryJitterFn = noJitter
				var active atomic.Pointer[controllableBackend]
				attachAutoProbeDelivery(w, &active)
				w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
					attempts.Add(1)
					b := newControllableBackend(func(ctx context.Context) error {
						if readyDelay > 0 {
							select {
							case <-time.After(readyDelay):
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						close(ready)
						<-ctx.Done()
						return ctx.Err()
					})
					active.Store(b)
					return b, nil
				}
			}

			var attemptsA, attemptsB, attemptsC atomic.Int32
			mw.mu.Lock()
			wireSlowHealthy(mw.watchers["repo-a"], 3500*time.Millisecond, &attemptsA)
			wireSlowHealthy(mw.watchers["repo-b"], 0, &attemptsB)
			mw.onWatcherCreated = func(prefix string, w *Watcher) {
				if prefix == resC.RepoPrefix {
					wireSlowHealthy(w, 3500*time.Millisecond, &attemptsC)
				}
			}
			mw.mu.Unlock()

			require.NoError(t, mw.Start())
			t.Cleanup(func() { _ = mw.Stop() })

			require.NoError(t, mw.AddRepoContext(context.Background(), resC.RepoPrefix, config.WatchConfig{Enabled: false, DebounceMs: 10}))

			assert.Equal(t, int32(1), attemptsA.Load())
			assert.Equal(t, int32(1), attemptsB.Load())
			assert.Equal(t, int32(1), attemptsC.Load())
			statuses := mw.RepoWatchStatuses()
			assert.Equal(t, WatchModeLive, statuses["repo-a"].Mode)
			assert.Equal(t, WatchModeLive, statuses["repo-b"].Mode)
			assert.Equal(t, WatchModeLive, statuses[resC.RepoPrefix].Mode)
			assert.Empty(t, mw.DegradedReason())
		})
	})
}

// TestMultiWatcher_Degraded22RepoStartupStaysWithin5sAndPromotesWithScaledBudget
// proves in synctest that when 1 of 22 repositories times out at startup:
//   - MultiWatcher.Start finishes in exactly 5s (never inflating to 15.5s),
//   - the 21 healthy repos come up live and the slow repo enters poller fallback,
//   - background promotion uses the semaphore-bounded scaled budget (not 22 peers)
//     and promotes a large repo requiring > 5s (e.g. 7s with 50k files) back to live.
func TestMultiWatcher_Degraded22RepoStartupStaysWithin5sAndPromotesWithScaledBudget(t *testing.T) {
	base := canonicalTempRoot(t)
	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	cm := newTestConfigManager(t)

	const totalRepos = 22
	entries := make([]config.RepoEntry, totalRepos)
	configs := make(map[string]config.WatchConfig, totalRepos)
	for i := range totalRepos {
		name := fmt.Sprintf("repo-%02d", i)
		dir := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		writeTestFile(t, filepath.Join(dir, "main.go"), fmt.Sprintf("package p%d\n\nfunc F%d() {}\n", i, i))
		entries[i] = config.RepoEntry{Path: dir, Name: name}
		configs[name] = config.WatchConfig{Enabled: false, DebounceMs: 10}
	}
	cm.Global().ReplaceRepos(entries)
	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	_, err := mi.IndexAll()
	require.NoError(t, err)

	// Give repo-00 50k tracked files so its background promotion budget scales
	// to 10.5s (concurrency 2 + 5s file bump) while initial startup stays flat 5s.
	idx0 := mi.GetIndexer("repo-00")
	require.NotNil(t, idx0)
	idx0.mtimeMu.Lock()
	for i := range 50_000 {
		idx0.fileMtimes[fmt.Sprintf("gen/f%d.go", i)] = 1
	}
	idx0.mtimeMu.Unlock()

	synctest.Test(t, func(t *testing.T) {
		mw, err := NewMultiWatcher(mi, configs, zap.NewNop())
		require.NoError(t, err)

		promotedCh := make(chan error, 4)
		var repo0Attempts atomic.Int32

		mw.mu.Lock()
		for prefix, w := range mw.watchers {
			w.startupBarrierMode = startupBarrierProbeConfirm
			w.nativeRetryJitterFn = noJitter
			p := prefix
			var active atomic.Pointer[controllableBackend]
			attachAutoProbeDelivery(w, &active)
			if p == "repo-00" {
				w.nativeRetryInitialDelay = 1 * time.Second
				w.nativeRetryMaxDelay = 2 * time.Second
				w.nativeRetryHook = func(_ int, err error) { promotedCh <- err }
				w.reconcileFn = func() {}
			}
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				attempt := int32(1)
				if p == "repo-00" {
					attempt = repo0Attempts.Add(1)
				}
				b := newControllableBackend(func(ctx context.Context) error {
					if p == "repo-00" {
						// Always needs 7s: exceeds flat 5s startup bound, but
						// succeeds under the 10.5s scaled promotion budget.
						_ = attempt
						select {
						case <-time.After(7 * time.Second):
							close(ready)
						case <-ctx.Done():
							return ctx.Err()
						}
					} else {
						close(ready)
					}
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}
		}
		w0 := mw.watchers["repo-00"]
		mw.mu.Unlock()

		// Confirm promotion budget uses semaphore width (2), not 22 startup peers.
		assert.Equal(t, 5*time.Second, w0.startupBackendReadyTimeout())
		assert.Equal(t, 10500*time.Millisecond, w0.promotionBackendReadyTimeout())

		startAt := time.Now()
		require.NoError(t, mw.Start())
		elapsed := time.Since(startAt)
		t.Cleanup(func() { _ = mw.Stop() })

		assert.Equal(t, 5*time.Second, elapsed,
			"degraded startup across 22 repos must stay within main's flat 5s bound")
		assert.Equal(t, int32(1), repo0Attempts.Load(),
			"timed-out startup must make 1 full 5s attempt before poller fallback")

		statuses := mw.RepoWatchStatuses()
		require.Len(t, statuses, totalRepos)
		assert.Equal(t, WatchModePoller, statuses["repo-00"].Mode)
		assert.True(t, statuses["repo-00"].PollerFallback)
		assert.True(t, statuses["repo-00"].Retrying)
		assert.False(t, statuses["repo-00"].NextRetryAt.IsZero())
		for i := 1; i < totalRepos; i++ {
			assert.Equal(t, WatchModeLive, statuses[fmt.Sprintf("repo-%02d", i)].Mode)
		}

		// Background promotion runs with the scaled 10.5s budget -> 7s repo promotes!
		require.NoError(t, <-promotedCh, "slow 7s repo must promote cleanly under scaled promotion budget")
		synctest.Wait()

		after := mw.RepoWatchStatuses()
		assert.Equal(t, WatchModeLive, after["repo-00"].Mode)
		assert.False(t, after["repo-00"].PollerFallback)
		assert.Empty(t, mw.DegradedReason())
	})
}

// TestWatcherStart_ReadyTimeoutHonorsStartupBarrierEnv proves that
// GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT governs Start's single full readiness
// budget (bounded to 2s total, not split or multiplied).
func TestWatcherStart_ReadyTimeoutHonorsStartupBarrierEnv(t *testing.T) {
	dir := t.TempDir()
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)

	t.Setenv("GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT", "2s")

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false}, zap.NewNop())
		require.NoError(t, err)
		w.nativeRetryJitterFn = noJitter
		var attempts atomic.Int32
		w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			attempts.Add(1)
			return newControllableBackend(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}

		startAt := time.Now()
		require.NoError(t, w.Start([]string{dir}))
		elapsed := time.Since(startAt)
		t.Cleanup(func() { _ = w.Stop() })

		assert.Equal(t, int32(1), attempts.Load(), "Start should make 1 full 2s attempt without halving the window")
		assert.Equal(t, 2*time.Second, elapsed, "total startup wait must equal the 2s env budget")
		reason := w.DegradedReason()
		assert.Contains(t, reason, "did not become ready within 2s",
			"GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT must govern the backend readiness timeout")
	})
}

// TestWatcherStart_BackgroundRetryPromotesFromPollerToLive proves in synctest
// with a controllable fake backend that when Start falls back to the adaptive
// poller:
//   - background retry promotes back to live once the backend succeeds,
//   - the fallback poller stops (Enabled=false),
//   - edits missed during fallback are reconciled (logged at Info, not Warn "event signal lost"),
//   - WatchStatus and DegradedReason clear,
//   - OnDegraded subscribers receive "" immediately on promotion,
//   - subsequent live events flow through the promoted backend.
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

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, logger)
		require.NoError(t, err)

		var allowLive atomic.Bool
		var active atomic.Pointer[controllableBackend]
		attachAutoProbeDelivery(w, &active)
		w.backendReadyTimeout = 100 * time.Millisecond
		w.nativeRetryInitialDelay = 500 * time.Millisecond
		w.nativeRetryMaxDelay = 1 * time.Second
		w.nativeRetryJitterFn = noJitter
		w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			b := newControllableBackend(func(ctx context.Context) error {
				if allowLive.Load() {
					close(ready)
				}
				<-ctx.Done()
				return ctx.Err()
			})
			active.Store(b)
			return b, nil
		}

		degradedCh := make(chan string, 8)
		w.OnDegraded(func(reason string) {
			degradedCh <- reason
		})
		promotedCh := make(chan error, 4)
		w.nativeRetryHook = func(_ int, err error) {
			promotedCh <- err
		}

		require.NoError(t, w.Start([]string{dir}))
		t.Cleanup(func() { _ = w.Stop() })

		st := w.WatchStatus()
		require.Equal(t, WatchModePoller, st.Mode)
		require.True(t, st.PollerFallback)
		require.NotEmpty(t, st.Reason)
		require.NotEmpty(t, w.DegradedReason())
		require.NotEmpty(t, <-degradedCh, "degraded callback must fire on fallback")

		// Edit while on poller fallback; promotion catch-up reconcile must index it.
		future := time.Now().Add(2 * time.Second)
		writeTestFile(t, filePath, "package sample\n\nfunc DuringFallback() {}\n")
		require.NoError(t, os.Chtimes(filePath, future, future))

		allowLive.Store(true)
		require.NoError(t, <-promotedCh, "background retry must promote cleanly")
		synctest.Wait()

		// Subscriber must immediately receive the recovery notification ("").
		select {
		case recovered := <-degradedCh:
			assert.Empty(t, recovered, "promotion must push recovery (empty reason) to degraded callback")
		default:
			t.Fatal("expected immediate recovery notification on OnDegraded callback after promotion")
		}

		cur := w.WatchStatus()
		assert.Equal(t, WatchModeLive, cur.Mode)
		assert.False(t, cur.PollerFallback)
		assert.Empty(t, w.DegradedReason())

		w.backendMu.Lock()
		pollerAfter := w.poller
		w.backendMu.Unlock()
		assert.Nil(t, pollerAfter, "fallback poller must be stopped and detached after promotion when Enabled=false")

		assert.NotEmpty(t, g.FindNodesByName("DuringFallback"), "promotion must reconcile edits missed during fallback")

		// Verify promotion reconcile logged at Info, never Warn "event signal lost".
		for _, entry := range logs.All() {
			if entry.Level >= zapcore.WarnLevel {
				assert.NotContains(t, entry.Message, "event signal lost",
					"expected promotion catch-up reconcile must not warn about lost event signals")
			}
		}
		foundPromoteInfo := false
		for _, entry := range logs.FilterLevelExact(zapcore.InfoLevel).All() {
			if entry.Message == "watcher: scheduling catch-up reconcile" {
				foundPromoteInfo = true
				break
			}
		}
		assert.True(t, foundPromoteInfo, "promotion catch-up reconcile should log at Info level")

		// Subsequent live events delivered through the promoted backend are indexed.
		writeTestFile(t, filePath, "package sample\n\nfunc AfterPromotion() {}\n")
		active.Load().events <- fswatcher.WatchEvent{
			Path:  filePath,
			Types: []fswatcher.EventType{fswatcher.EventMod},
		}
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		assert.NotEmpty(t, g.FindNodesByName("AfterPromotion"), "promoted live watcher must process live events")
	})
}

// TestWatcherStart_BackgroundRetryKeepsOptInPollerWhenEnabled verifies in
// synctest that WatchConfig.Enabled=true keeps its belt-and-braces poller
// running after promoting back to live native watching.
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

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
		require.NoError(t, err)

		var allowLive atomic.Bool
		var active atomic.Pointer[controllableBackend]
		attachAutoProbeDelivery(w, &active)
		w.backendReadyTimeout = 100 * time.Millisecond
		w.nativeRetryInitialDelay = 200 * time.Millisecond
		w.nativeRetryMaxDelay = 400 * time.Millisecond
		w.nativeRetryJitterFn = noJitter
		w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			b := newControllableBackend(func(ctx context.Context) error {
				if allowLive.Load() {
					close(ready)
				}
				<-ctx.Done()
				return ctx.Err()
			})
			active.Store(b)
			return b, nil
		}

		promotedCh := make(chan error, 4)
		w.nativeRetryHook = func(_ int, err error) {
			promotedCh <- err
		}

		require.NoError(t, w.Start([]string{dir}))
		t.Cleanup(func() { _ = w.Stop() })
		require.True(t, w.WatchStatus().PollerFallback)

		allowLive.Store(true)
		require.NoError(t, <-promotedCh)
		synctest.Wait()

		assert.False(t, w.WatchStatus().PollerFallback)
		w.backendMu.Lock()
		pollerAfter := w.poller
		w.backendMu.Unlock()
		assert.NotNil(t, pollerAfter, "opt-in belt-and-braces poller must remain active after promotion")
	})
}

// TestWatcherStart_BackgroundRetryBackoffCapAndStopDuringRetry uses synctest's
// virtual clock (with identity jitter hook) to verify the full production
// exponential backoff schedule (30s -> 1m -> 2m -> 4m -> 8m -> 10m cap), passes
// hook observations over a channel to assert strictly on the test goroutine,
// and confirms Stop interrupts a parked retry timer immediately.
func TestWatcherStart_BackgroundRetryBackoffCapAndStopDuringRetry(t *testing.T) {
	dir := t.TempDir()
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false}, zap.NewNop())
		require.NoError(t, err)
		w.backendReadyTimeout = 50 * time.Millisecond
		w.nativeRetryJitterFn = noJitter
		w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			return newControllableBackend(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}

		type retryEvent struct {
			attempt int
			err     error
			at      time.Time
		}
		eventsCh := make(chan retryEvent, 16)
		w.nativeRetryHook = func(attempt int, err error) {
			eventsCh <- retryEvent{attempt: attempt, err: err, at: time.Now()}
		}

		startAt := time.Now()
		require.NoError(t, w.Start([]string{dir}))
		startFinishedAt := time.Now()
		assert.Equal(t, 50*time.Millisecond, startFinishedAt.Sub(startAt))

		wantDelays := []time.Duration{
			30 * time.Second,
			1 * time.Minute,
			2 * time.Minute,
			4 * time.Minute,
			8 * time.Minute,
			10 * time.Minute,
			10 * time.Minute,
		}
		got := make([]retryEvent, 0, len(wantDelays))
		for range wantDelays {
			ev := <-eventsCh
			require.Error(t, ev.err)
			got = append(got, ev)
		}
		synctest.Wait()

		st := w.WatchStatus()
		assert.Equal(t, WatchModePoller, st.Mode)
		assert.True(t, st.PollerFallback)
		assert.Equal(t, 7, st.RetryCount)
		assert.True(t, st.Retrying)
		assert.False(t, st.NextRetryAt.IsZero())

		prev := startFinishedAt
		for i, want := range wantDelays {
			assert.Equal(t, i+1, got[i].attempt)
			assert.Equal(t, want+50*time.Millisecond, got[i].at.Sub(prev), "retry %d spacing", i+1)
			prev = got[i].at
		}

		stopStart := time.Now()
		require.NoError(t, w.Stop())
		assert.Zero(t, time.Since(stopStart), "Stop must interrupt pending retry timer immediately")
	})
}

// TestJitterRetryDelayAndSharedPromotionConcurrency verifies that production
// retry jitter stays within ±20% (and spreads wakeups) and that MultiWatcher's
// shared promotion semaphore limits concurrent promotion attempts to 2 across
// repos while unblocking promptly on Stop.
func TestJitterRetryDelayAndSharedPromotionConcurrency(t *testing.T) {
	const base = 30 * time.Second
	minAllowed := base - base/5
	maxAllowed := base + base/5
	seen := make(map[time.Duration]struct{})
	for range 64 {
		d := jitterRetryDelay(base)
		assert.GreaterOrEqual(t, d, minAllowed)
		assert.LessOrEqual(t, d, maxAllowed)
		seen[d] = struct{}{}
	}
	assert.Greater(t, len(seen), 1, "jitterRetryDelay must vary delays across samples")

	// 6 watchers sharing a MultiWatcher-sized promotion semaphore (cap 2).
	sem := make(chan struct{}, defaultWatcherPromoteConcurrency)
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	entered := make(chan struct{}, 6)
	release := make(chan struct{})

	watchers := make([]*Watcher, 6)
	for i := range watchers {
		dir := t.TempDir()
		idx := newTestIndexer(graph.New())
		idx.SetRootPath(dir)
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false}, zap.NewNop())
		require.NoError(t, err)
		w.backendReadyTimeout = 5 * time.Second
		w.nativeRetryInitialDelay = 5 * time.Millisecond
		w.nativeRetryMaxDelay = 50 * time.Millisecond
		w.nativeRetryJitterFn = noJitter
		w.nativePromoteSem = sem

		var calls atomic.Int32
		w.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			n := calls.Add(1)
			return newControllableBackend(func(ctx context.Context) error {
				if n == 1 {
					// Initial Start enters poller fallback immediately via ENOSPC.
					return syscall.ENOSPC
				}
				cur := inFlight.Add(1)
				defer inFlight.Add(-1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				<-ctx.Done()
				return ctx.Err()
			}), nil
		}
		require.NoError(t, w.Start([]string{dir}))
		watchers[i] = w
	}

	// Wait for the 2 semaphore slots to fill and give the other 4 watchers
	// plenty of time to wake and queue on the semaphore.
	<-entered
	<-entered
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(defaultWatcherPromoteConcurrency), inFlight.Load(),
		"exactly %d promotion attempts should be active while others wait on the semaphore", defaultWatcherPromoteConcurrency)
	assert.LessOrEqual(t, maxInFlight.Load(), int32(defaultWatcherPromoteConcurrency),
		"concurrent background promotion attempts must be capped at %d", defaultWatcherPromoteConcurrency)

	// Stop all watchers while 2 are active and 4 are queued on the semaphore.
	for _, w := range watchers {
		require.NoError(t, w.Stop())
	}
	close(release)
	require.Eventually(t, func() bool {
		return inFlight.Load() == 0
	}, time.Second, 5*time.Millisecond)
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
		w.nativeRetryInitialDelay = 100 * time.Millisecond
		w.nativeRetryJitterFn = noJitter

		var attemptNum atomic.Int32
		inFlightEntered := make(chan struct{})
		var retryBackend atomic.Pointer[controllableBackend]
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
				retryBackend.Store(b)
			}
			return b, nil
		}

		require.NoError(t, w.Start([]string{dir}))
		<-inFlightEntered
		require.NoError(t, w.Stop())
		assert.True(t, retryBackend.Load().closed.Load(), "in-flight promotion backend must be closed on Stop")
	})
}

// TestWatcherStopRacingInFlightPromotionCommit exercises Stop() racing directly
// with tryPromoteNative's commit critical section (both immediately before and
// immediately after installing the promoted backend) plus an unhooked stress
// loop under -race, guaranteeing zero races, zero deadlocks, and zero leaked
// backends/pollers/goroutines.
func TestWatcherStopRacingInFlightPromotionCommit(t *testing.T) {
	for _, window := range []string{"before_commit", "after_commit"} {
		t.Run(window, func(t *testing.T) {
			dir := canonicalTempRoot(t)
			idx := newTestIndexer(graph.New())
			idx.SetRootPath(dir)

			synctest.Test(t, func(t *testing.T) {
				w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
				require.NoError(t, err)
				w.backendReadyTimeout = 50 * time.Millisecond
				w.nativeRetryInitialDelay = 50 * time.Millisecond
				w.nativeRetryMaxDelay = 100 * time.Millisecond
				w.nativeRetryJitterFn = noJitter

				var attempts atomic.Int32
				var promotedBackend atomic.Pointer[controllableBackend]
				var active atomic.Pointer[controllableBackend]
				attachAutoProbeDelivery(w, &active)
				w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
					n := attempts.Add(1)
					b := newControllableBackend(func(ctx context.Context) error {
						if n >= 2 {
							close(ready)
						}
						<-ctx.Done()
						return ctx.Err()
					})
					active.Store(b)
					if n >= 2 {
						promotedBackend.Store(b)
					}
					return b, nil
				}

				hookReached := make(chan struct{})
				releaseHook := make(chan struct{})
				hook := func() {
					close(hookReached)
					<-releaseHook
				}
				if window == "before_commit" {
					w.beforePromoteCommit = hook
				} else {
					w.afterPromoteCommit = hook
				}

				require.NoError(t, w.Start([]string{dir}))
				<-hookReached

				stopDone := make(chan error, 1)
				go func() {
					stopDone <- w.Stop()
				}()
				synctest.Wait()
				close(releaseHook)

				require.NoError(t, <-stopDone, "Stop racing %s must complete cleanly", window)
				synctest.Wait()
				require.NotNil(t, promotedBackend.Load())
				assert.True(t, promotedBackend.Load().closed.Load(),
					"promoted backend must be closed when Stop races %s", window)
			})
		})
	}

	t.Run("concurrent_stress", func(t *testing.T) {
		for range 12 {
			dir := canonicalTempRoot(t)
			idx := newTestIndexer(graph.New())
			idx.SetRootPath(dir)
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
			require.NoError(t, err)
			w.backendReadyTimeout = 10 * time.Millisecond
			w.nativeRetryInitialDelay = 2 * time.Millisecond
			w.nativeRetryMaxDelay = 5 * time.Millisecond
			w.nativeRetryJitterFn = noJitter

			var attempts atomic.Int32
			var active atomic.Pointer[controllableBackend]
			attachAutoProbeDelivery(w, &active)
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				n := attempts.Add(1)
				b := newControllableBackend(func(ctx context.Context) error {
					if n >= 2 {
						close(ready)
					}
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}
			require.NoError(t, w.Start([]string{dir}))
			time.Sleep(time.Millisecond)
			require.NoError(t, w.Stop())
		}
	})
}

// TestWatcherStart_ENOSPCPromotionFullAndPartialCoverage verifies both halves
// of Linux inotify ENOSPC handling:
//   - On background promotion after initial ENOSPC fallback, a candidate
//     backend that still hits ENOSPC on subdirectories (EventsPartial > 0) is
//     rejected and closed, keeping the actionable fs.inotify.max_user_watches
//     degraded reason and poller fallback intact.
//   - Once a subsequent retry attaches with EventsPartial == 0, promotion
//     succeeds cleanly, clears DegradedReason and WatchStatus, stops the
//     fallback poller, and notifies subscribers.
//   - On initial Start, partial subdirectory ENOSPC (EventsPartial > 0) still
//     sets the actionable degraded warning and starts the adaptive poller.
func TestWatcherStart_ENOSPCPromotionFullAndPartialCoverage(t *testing.T) {
	t.Run("promotion_rejects_partial_enospc_then_recovers_on_full", func(t *testing.T) {
		dir := canonicalTempRoot(t)
		idx := newTestIndexer(graph.New())
		idx.SetRootPath(dir)

		synctest.Test(t, func(t *testing.T) {
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
			require.NoError(t, err)
			w.startupBarrierMode = startupBarrierProbeConfirm
			w.backendReadyTimeout = 200 * time.Millisecond
			w.nativeRetryInitialDelay = 100 * time.Millisecond
			w.nativeRetryMaxDelay = 200 * time.Millisecond
			w.nativeRetryJitterFn = noJitter

			var phase atomic.Int32 // 0 = root ENOSPC, 1 = partial subdir ENOSPC, 2 = full coverage
			var partialCandidate atomic.Pointer[controllableBackend]
			var active atomic.Pointer[controllableBackend]
			attachAutoProbeDelivery(w, &active)

			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				p := phase.Load()
				b := newControllableBackend(func(ctx context.Context) error {
					if p == 0 {
						return syscall.ENOSPC
					}
					if p == 1 {
						bPartial := active.Load()
						if bPartial != nil {
							bPartial.partialEvents.Store(3)
						}
					}
					close(ready)
					<-ctx.Done()
					return ctx.Err()
				})
				if p == 1 {
					b.partialEvents.Store(3)
					partialCandidate.Store(b)
				}
				active.Store(b)
				return b, nil
			}

			degradedCh := make(chan string, 8)
			w.OnDegraded(func(reason string) { degradedCh <- reason })
			retryCh := make(chan error, 8)
			w.nativeRetryHook = func(_ int, err error) { retryCh <- err }

			require.NoError(t, w.Start([]string{dir}))
			t.Cleanup(func() { _ = w.Stop() })

			require.Equal(t, WatchModePoller, w.WatchStatus().Mode)
			require.True(t, w.WatchStatus().PollerFallback)
			require.Contains(t, w.DegradedReason(), "fs.inotify.max_user_watches")
			require.Contains(t, <-degradedCh, "fs.inotify.max_user_watches")

			// Retry #1: root watch succeeds, but subdirectories hit ENOSPC (EventsPartial == 3).
			phase.Store(1)
			retryErr1 := <-retryCh
			require.ErrorIs(t, retryErr1, syscall.ENOSPC,
				"partial subdirectory ENOSPC during promotion must fail promotion")
			synctest.Wait()

			require.NotNil(t, partialCandidate.Load())
			assert.True(t, partialCandidate.Load().closed.Load(),
				"aborted partial ENOSPC candidate must be closed to release watches")
			assert.Contains(t, w.DegradedReason(), "fs.inotify.max_user_watches",
				"partial ENOSPC must NOT clear the actionable max_user_watches warning")
			assert.Equal(t, WatchModePoller, w.WatchStatus().Mode)
			assert.True(t, w.WatchStatus().PollerFallback)
			w.backendMu.Lock()
			pollerStillRunning := w.poller != nil
			w.backendMu.Unlock()
			assert.True(t, pollerStillRunning, "adaptive poller must keep covering unwatched subtrees")

			// Retry #2: full coverage (EventsPartial == 0) promotes cleanly.
			phase.Store(2)
			retryErr2 := <-retryCh
			require.NoError(t, retryErr2)
			synctest.Wait()

			assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)
			assert.False(t, w.WatchStatus().PollerFallback)
			assert.Empty(t, w.DegradedReason())
			assert.Empty(t, <-degradedCh, "full ENOSPC recovery must notify degraded callback")
			w.backendMu.Lock()
			pollerAfter := w.poller
			w.backendMu.Unlock()
			assert.Nil(t, pollerAfter)
		})
	})

	t.Run("initial_start_partial_enospc_stays_degraded_with_poller", func(t *testing.T) {
		dir := canonicalTempRoot(t)
		idx := newTestIndexer(graph.New())
		idx.SetRootPath(dir)

		synctest.Test(t, func(t *testing.T) {
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
			require.NoError(t, err)
			w.startupBarrierMode = startupBarrierProbeConfirm
			w.backendReadyTimeout = 200 * time.Millisecond

			var active atomic.Pointer[controllableBackend]
			attachAutoProbeDelivery(w, &active)
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				b := newControllableBackend(func(ctx context.Context) error {
					close(ready)
					<-ctx.Done()
					return ctx.Err()
				})
				b.partialEvents.Store(2)
				active.Store(b)
				return b, nil
			}

			require.NoError(t, w.Start([]string{dir}))
			t.Cleanup(func() { _ = w.Stop() })

			assert.Contains(t, w.DegradedReason(), "fs.inotify.max_user_watches")
			assert.Contains(t, w.WatchStatus().Reason, "fs.inotify.max_user_watches")
			w.backendMu.Lock()
			poller := w.poller
			w.backendMu.Unlock()
			assert.NotNil(t, poller, "adaptive poller must start to cover unwatched subdirectories")
		})
	})
}

// TestWatcherStart_LinuxProbeNeverDeliveredFallsBackAndRetries proves that a
// Linux backend which signals ready immediately but never delivers its probe
// event falls back cleanly to the adaptive poller within the bounded startup
// budget, schedules background retries, and promotes once a retry delivers the
// probe.
func TestWatcherStart_LinuxProbeNeverDeliveredFallsBackAndRetries(t *testing.T) {
	dir := canonicalTempRoot(t)
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)

	synctest.Test(t, func(t *testing.T) {
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
		require.NoError(t, err)
		w.startupBarrierMode = startupBarrierProbeConfirm
		w.backendReadyTimeout = 400 * time.Millisecond
		w.nativeRetryInitialDelay = 200 * time.Millisecond
		w.nativeRetryMaxDelay = 400 * time.Millisecond
		w.nativeRetryJitterFn = noJitter

		var deliverProbe atomic.Bool
		var active atomic.Pointer[controllableBackend]
		w.confirmProbeWritten = func(probe string) {
			if deliverProbe.Load() {
				if b := active.Load(); b != nil {
					b.events <- fswatcher.WatchEvent{
						Path:  probe,
						Types: []fswatcher.EventType{fswatcher.EventCreate},
					}
				}
			}
		}
		var attempts atomic.Int32
		w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			attempts.Add(1)
			b := newControllableBackend(func(ctx context.Context) error {
				close(ready)
				<-ctx.Done()
				return ctx.Err()
			})
			active.Store(b)
			return b, nil
		}

		retryCh := make(chan error, 4)
		w.nativeRetryHook = func(_ int, err error) { retryCh <- err }

		startAt := time.Now()
		require.NoError(t, w.Start([]string{dir}))
		elapsed := time.Since(startAt)
		t.Cleanup(func() { _ = w.Stop() })

		assert.Equal(t, int32(1), attempts.Load())
		assert.Equal(t, 400*time.Millisecond, elapsed,
			"Linux ready-but-no-probe timeout must stay bounded to startup budget")
		st := w.WatchStatus()
		assert.Equal(t, WatchModePoller, st.Mode)
		assert.True(t, st.PollerFallback)
		assert.True(t, st.Retrying)
		assert.False(t, st.NextRetryAt.IsZero())
		assert.NotEmpty(t, w.DegradedReason())

		// Allow the probe to be delivered on background retry -> promotes to live.
		deliverProbe.Store(true)
		require.NoError(t, <-retryCh)
		synctest.Wait()

		assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)
		assert.False(t, w.WatchStatus().PollerFallback)
		assert.Empty(t, w.DegradedReason())
	})
}

// TestWatcherConfirmationReplayPreservesEventOrder proves that buffered events
// collected during Linux startup confirmation are ALWAYS replayed before
// w.loop() processes newer live events — on both initial Start and background
// promotion — so a newer live event (e.g. Remove on older.go or Mod on newer.go)
// can never be overtaken by an older buffered event (e.g. Create on older.go).
func TestWatcherConfirmationReplayPreservesEventOrder(t *testing.T) {
	runCase := func(t *testing.T, viaPromotion bool) {
		dir := canonicalTempRoot(t)
		olderPath := filepath.Join(dir, "older.go")
		newerPath := filepath.Join(dir, "newer.go")
		writeTestFile(t, olderPath, "package sample\n\nfunc Older() {}\n")
		writeTestFile(t, newerPath, "package sample\n\nfunc Newer() {}\n")

		g := graph.New()
		registry := parser.NewRegistry()
		registry.Register(languages.NewGoExtractor())
		idx := New(g, registry, config.Default().Index, zap.NewNop())
		idx.search = search.NewNull()
		_, err := idx.Index(dir)
		require.NoError(t, err)

		// Remove olderPath on disk so a newer EventRemove must evict Older()
		// after the older buffered EventCreate is replayed first.
		require.NoError(t, os.Remove(olderPath))

		synctest.Test(t, func(t *testing.T) {
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
			require.NoError(t, err)
			w.startupBarrierMode = startupBarrierProbeConfirm
			w.backendReadyTimeout = 200 * time.Millisecond
			w.nativeRetryInitialDelay = 50 * time.Millisecond
			w.nativeRetryMaxDelay = 100 * time.Millisecond
			w.nativeRetryJitterFn = noJitter

			var seenMu sync.Mutex
			var seenOrder []string
			threeSeen := make(chan struct{})
			var closedThree sync.Once
			w.OnSourceEvent(func(path string) {
				seenMu.Lock()
				seenOrder = append(seenOrder, filepath.Base(path))
				done := len(seenOrder) >= 3
				seenMu.Unlock()
				if done {
					closedThree.Do(func() { close(threeSeen) })
				}
			})

			var attempts atomic.Int32
			var active atomic.Pointer[controllableBackend]
			w.confirmProbeWritten = func(probe string) {
				b := active.Load()
				if b == nil {
					return
				}
				// Enqueue strictly in order:
				//   1. older.go Create (buffered during confirmation)
				//   2. probe Create (ends confirmation)
				//   3. older.go Remove + newer.go Mod (queued in b.events for w.loop())
				b.events <- fswatcher.WatchEvent{
					Path:  olderPath,
					Types: []fswatcher.EventType{fswatcher.EventCreate},
				}
				b.events <- fswatcher.WatchEvent{
					Path:  probe,
					Types: []fswatcher.EventType{fswatcher.EventCreate},
				}
				b.events <- fswatcher.WatchEvent{
					Path:  olderPath,
					Types: []fswatcher.EventType{fswatcher.EventRemove},
				}
				b.events <- fswatcher.WatchEvent{
					Path:  newerPath,
					Types: []fswatcher.EventType{fswatcher.EventMod},
				}
			}

			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				n := attempts.Add(1)
				b := newControllableBackend(func(ctx context.Context) error {
					if !viaPromotion || n >= 2 {
						close(ready)
					}
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}

			promotedCh := make(chan error, 4)
			if viaPromotion {
				w.nativeRetryHook = func(_ int, err error) { promotedCh <- err }
			}

			require.NoError(t, w.Start([]string{dir}))
			t.Cleanup(func() { _ = w.Stop() })

			if viaPromotion {
				require.NoError(t, <-promotedCh)
			}

			<-threeSeen
			time.Sleep(50 * time.Millisecond)
			synctest.Wait()

			seenMu.Lock()
			got := append([]string(nil), seenOrder...)
			seenMu.Unlock()
			require.GreaterOrEqual(t, len(got), 3)
			assert.Equal(t, []string{"older.go", "older.go", "newer.go"}, got[:3],
				"buffered confirmation events must be replayed strictly before loop() delivers newer live events")
			assert.Empty(t, g.FindNodesByName("Older"),
				"newer live Remove must win over older buffered Create")
			assert.NotEmpty(t, g.FindNodesByName("Newer"))
		})
	}

	t.Run("initial_start", func(t *testing.T) { runCase(t, false) })
	t.Run("background_promotion", func(t *testing.T) { runCase(t, true) })
}

// TestWatcherStart_PermanentSlowMountNotFallback verifies that slow-watch
// mounts (e.g. WSL /mnt/c, NFS, SMB) get WatchModePollerPermanent with
// PollerFallback=false, Retrying=false, and empty DegradedReason.
func TestWatcherStart_PermanentSlowMountNotFallback(t *testing.T) {
	dir := canonicalTempRoot(t)
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)

	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)
	w.slowWatchMountFn = func(string) bool { return true }

	require.NoError(t, w.Start([]string{dir}))
	t.Cleanup(func() { _ = w.Stop() })

	st := w.WatchStatus()
	assert.Equal(t, WatchModePollerPermanent, st.Mode)
	assert.False(t, st.PollerFallback, "permanent slow-watch mount must not flag PollerFallback")
	assert.False(t, st.Retrying, "permanent slow-watch mount must not retry live watching")
	assert.True(t, st.NextRetryAt.IsZero())
	assert.Zero(t, st.RetryCount)
	assert.Empty(t, w.DegradedReason(), "permanent slow-watch mount must not mark watcher degraded")
	w.backendMu.Lock()
	hasPoller := w.poller != nil
	w.backendMu.Unlock()
	assert.True(t, hasPoller, "adaptive poller must run on slow-watch mount")
}

// setupTwoRepoMultiIndexer builds a two-repo MultiIndexer and watch configs
// outside a synctest bubble so callers can construct MultiWatcher inside
// synctest.Test and have mw.done and all per-repo w.done belong to the bubble.
func setupTwoRepoMultiIndexer(t *testing.T) (*MultiIndexer, map[string]config.WatchConfig) {
	t.Helper()
	base := canonicalTempRoot(t)
	repoADir := filepath.Join(base, "repo-a")
	repoBDir := filepath.Join(base, "repo-b")
	require.NoError(t, os.MkdirAll(repoADir, 0o755))
	require.NoError(t, os.MkdirAll(repoBDir, 0o755))
	writeTestFile(t, filepath.Join(repoADir, "main.go"), "package a\n\nfunc HelloA() {}\n")
	writeTestFile(t, filepath.Join(repoBDir, "main.go"), "package b\n\nfunc HelloB() {}\n")

	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{
		{Path: repoADir, Name: "repo-a"},
		{Path: repoBDir, Name: "repo-b"},
	})
	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	_, err := mi.IndexAll()
	require.NoError(t, err)

	configs := map[string]config.WatchConfig{
		"repo-a": {Enabled: false, DebounceMs: 10},
		"repo-b": {Enabled: false, DebounceMs: 10},
	}
	return mi, configs
}

// TestMultiWatcher_PartialFallbackReportsRecoversAndUntracks verifies inside
// synctest (virtual clock + deterministic fake backends, zero wall-clock flake
// under -race) that:
//   - RepoWatchStatuses separates poller fallback from live repos,
//   - OnDegraded pushes recovery ("") only once EVERY degraded repo recovers
//     (when 2 repos degrade and 1 recovers, it pushes the remaining degraded
//     repo's reason first, then "" when the second recovers),
//   - RemoveRepo during active poller fallback cleans up without disturbing
//     sibling repos.
func TestMultiWatcher_PartialFallbackReportsRecoversAndUntracks(t *testing.T) {
	t.Run("partial_fallback_and_recovery", func(t *testing.T) {
		mi, configs := setupTwoRepoMultiIndexer(t)
		synctest.Test(t, func(t *testing.T) {
			mw, err := NewMultiWatcher(mi, configs, zap.NewNop())
			require.NoError(t, err)

			var allowRepoA, allowRepoB atomic.Bool
			var activeA, activeB atomic.Pointer[controllableBackend]
			retryACh := make(chan error, 8)
			mw.mu.Lock()
			for _, pair := range []struct {
				w      *Watcher
				allow  *atomic.Bool
				active *atomic.Pointer[controllableBackend]
				hook   func(int, error)
			}{
				{mw.watchers["repo-a"], &allowRepoA, &activeA, func(_ int, err error) { retryACh <- err }},
				{mw.watchers["repo-b"], &allowRepoB, &activeB, nil},
			} {
				w := pair.w
				allow := pair.allow
				active := pair.active
				w.backendReadyTimeout = 500 * time.Millisecond
				w.nativeRetryInitialDelay = 1 * time.Second
				w.nativeRetryMaxDelay = 2 * time.Second
				w.nativeRetryJitterFn = noJitter
				w.nativeRetryHook = pair.hook
				attachAutoProbeDelivery(w, active)
				w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
					b := newControllableBackend(func(ctx context.Context) error {
						if allow.Load() {
							close(ready)
						}
						<-ctx.Done()
						return ctx.Err()
					})
					active.Store(b)
					return b, nil
				}
			}
			mw.mu.Unlock()

			// Start with repo-a timing out and repo-b live.
			allowRepoB.Store(true)
			require.NoError(t, mw.Start())
			t.Cleanup(func() { _ = mw.Stop() })

			degradedCh := make(chan string, 16)
			mw.OnDegraded(func(reason string) {
				degradedCh <- reason
			})

			// Registration replays repo-a's startup degradation.
			require.Contains(t, <-degradedCh, "repo-a")

			statuses := mw.RepoWatchStatuses()
			require.Len(t, statuses, 2)
			assert.Equal(t, WatchModePoller, statuses["repo-a"].Mode)
			assert.True(t, statuses["repo-a"].PollerFallback)
			assert.True(t, statuses["repo-a"].Retrying)
			assert.False(t, statuses["repo-a"].NextRetryAt.IsZero())
			assert.NotEmpty(t, statuses["repo-a"].Reason)
			assert.Equal(t, WatchModeLive, statuses["repo-b"].Mode)
			assert.False(t, statuses["repo-b"].PollerFallback)
			assert.Contains(t, mw.DegradedReason(), "repo-a")

			// Promote repo-a back to live watching -> subscriber receives "" recovery.
			allowRepoA.Store(true)
			require.NoError(t, <-retryACh)
			synctest.Wait()

			st := mw.RepoWatchStatuses()
			assert.Equal(t, WatchModeLive, st["repo-a"].Mode)
			assert.False(t, st["repo-a"].PollerFallback)
			assert.Empty(t, mw.DegradedReason())

			select {
			case recovered := <-degradedCh:
				assert.Empty(t, recovered, "MultiWatcher.OnDegraded must push empty string once all repos recover")
			default:
				t.Fatal("expected immediate MultiWatcher.OnDegraded recovery push")
			}
		})
	})

	t.Run("remove_repo_during_poller_fallback", func(t *testing.T) {
		mi, configs := setupTwoRepoMultiIndexer(t)
		synctest.Test(t, func(t *testing.T) {
			mw, err := NewMultiWatcher(mi, configs, zap.NewNop())
			require.NoError(t, err)

			var activeB atomic.Pointer[controllableBackend]
			mw.mu.Lock()
			wa := mw.watchers["repo-a"]
			wb := mw.watchers["repo-b"]
			wa.backendReadyTimeout = 200 * time.Millisecond
			wa.nativeRetryInitialDelay = 10 * time.Second
			wa.nativeRetryJitterFn = noJitter
			wa.newBackend = func(...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				return newControllableBackend(func(ctx context.Context) error {
					<-ctx.Done()
					return ctx.Err()
				}), nil
			}
			attachAutoProbeDelivery(wb, &activeB)
			wb.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				b := newControllableBackend(func(ctx context.Context) error {
					close(ready)
					<-ctx.Done()
					return ctx.Err()
				})
				activeB.Store(b)
				return b, nil
			}
			mw.mu.Unlock()

			require.NoError(t, mw.Start())
			t.Cleanup(func() { _ = mw.Stop() })
			require.True(t, mw.RepoWatchStatuses()["repo-a"].PollerFallback)

			require.NoError(t, mw.RemoveRepo("repo-a"))
			afterRemove := mw.RepoWatchStatuses()
			_, exists := afterRemove["repo-a"]
			assert.False(t, exists, "removed repo must disappear from RepoWatchStatuses")
			assert.Equal(t, WatchModeLive, afterRemove["repo-b"].Mode)
		})
	})

	t.Run("two_degraded_repos_recover_sequentially", func(t *testing.T) {
		mi, configs := setupTwoRepoMultiIndexer(t)
		synctest.Test(t, func(t *testing.T) {
			mw, err := NewMultiWatcher(mi, configs, zap.NewNop())
			require.NoError(t, err)

			var allowA, allowB atomic.Bool
			var activeA, activeB atomic.Pointer[controllableBackend]
			retryA := make(chan error, 8)
			retryB := make(chan error, 8)
			mw.mu.Lock()
			for _, pair := range []struct {
				w      *Watcher
				allow  *atomic.Bool
				active *atomic.Pointer[controllableBackend]
				delay  time.Duration
				ch     chan error
			}{
				{mw.watchers["repo-a"], &allowA, &activeA, 1 * time.Second, retryA},
				{mw.watchers["repo-b"], &allowB, &activeB, 5 * time.Second, retryB},
			} {
				w := pair.w
				allow := pair.allow
				active := pair.active
				ch := pair.ch
				w.backendReadyTimeout = 200 * time.Millisecond
				w.nativeRetryInitialDelay = pair.delay
				w.nativeRetryMaxDelay = pair.delay
				w.nativeRetryJitterFn = noJitter
				w.nativeRetryHook = func(_ int, err error) { ch <- err }
				attachAutoProbeDelivery(w, active)
				w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
					b := newControllableBackend(func(ctx context.Context) error {
						if allow.Load() {
							close(ready)
						}
						<-ctx.Done()
						return ctx.Err()
					})
					active.Store(b)
					return b, nil
				}
			}
			mw.mu.Unlock()

			require.NoError(t, mw.Start())
			t.Cleanup(func() { _ = mw.Stop() })

			var notifMu sync.Mutex
			var notifs []string
			mw.OnDegraded(func(reason string) {
				notifMu.Lock()
				notifs = append(notifs, reason)
				notifMu.Unlock()
			})
			notifMu.Lock()
			notifs = nil
			notifMu.Unlock()

			// repo-a promotes at t=1s while repo-b is still on poller fallback.
			allowA.Store(true)
			require.NoError(t, <-retryA)
			synctest.Wait()

			assert.Equal(t, WatchModeLive, mw.RepoWatchStatuses()["repo-a"].Mode)
			notifMu.Lock()
			afterA := append([]string(nil), notifs...)
			notifMu.Unlock()
			require.NotEmpty(t, afterA)
			for _, msg := range afterA {
				assert.NotEmpty(t, msg, "must not push full recovery while repo-b is still degraded")
				assert.Contains(t, msg, "repo-b")
			}

			// repo-b promotes at t=5s -> now OnDegraded pushes "".
			allowB.Store(true)
			require.NoError(t, <-retryB)
			synctest.Wait()

			notifMu.Lock()
			finalNotif := ""
			if len(notifs) > 0 {
				finalNotif = notifs[len(notifs)-1]
			}
			notifMu.Unlock()
			assert.Empty(t, finalNotif, "must push empty recovery reason once all degraded repos recover")
		})
	})
}

// TestMultiWatcher_ConcurrentRecoveryAndDegradationNeverClearsReadiness
// deterministically reproduces and guards the race where repo-a recovers while
// repo-b degrades concurrently:
//   - Subtest 1 pauses repo-a inside OnDegraded("") while repo-b calls
//     markDegraded; serialized aggregate reads guarantee the final pushed
//     readiness state reflects repo-b's degradation instead of being cleared.
//   - Subtest 2 runs concurrent recovery/degradation races under -race across
//     many iterations and asserts the final pushed state always matches the
//     true degraded state.
func TestMultiWatcher_ConcurrentRecoveryAndDegradationNeverClearsReadiness(t *testing.T) {
	t.Run("interleaved_recovery_then_concurrent_degrade", func(t *testing.T) {
		mi, configs := setupTwoRepoMultiIndexer(t)
		mw, err := NewMultiWatcher(mi, configs, zap.NewNop())
		require.NoError(t, err)

		var allowA, allowB atomic.Bool
		allowB.Store(true)
		var activeA, activeB atomic.Pointer[controllableBackend]
		mw.mu.Lock()
		for _, pair := range []struct {
			w      *Watcher
			allow  *atomic.Bool
			active *atomic.Pointer[controllableBackend]
		}{
			{mw.watchers["repo-a"], &allowA, &activeA},
			{mw.watchers["repo-b"], &allowB, &activeB},
		} {
			w := pair.w
			allow := pair.allow
			active := pair.active
			w.startupBarrierMode = startupBarrierProbeConfirm
			w.backendReadyTimeout = 50 * time.Millisecond
			w.nativeRetryInitialDelay = 10 * time.Minute
			w.nativeRetryJitterFn = noJitter
			attachAutoProbeDelivery(w, active)
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				b := newControllableBackend(func(ctx context.Context) error {
					if allow.Load() {
						close(ready)
					}
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}
		}
		wa := mw.watchers["repo-a"]
		wb := mw.watchers["repo-b"]
		mw.mu.Unlock()

		require.NoError(t, mw.Start())
		t.Cleanup(func() { _ = mw.Stop() })

		var stateMu sync.Mutex
		pushedDegraded := ""
		aEnteredClear := make(chan struct{})
		releaseAClear := make(chan struct{})
		var pausedOnce sync.Once

		mw.OnDegraded(func(reason string) {
			if reason == "" {
				pausedOnce.Do(func() {
					close(aEnteredClear)
					<-releaseAClear
				})
			}
			stateMu.Lock()
			pushedDegraded = reason
			stateMu.Unlock()
		})

		aDone := make(chan struct{})
		go func() {
			defer close(aDone)
			wa.clearDegraded()
		}()
		<-aEnteredClear

		bDone := make(chan struct{})
		go func() {
			defer close(bDone)
			wb.markDegraded("repo-b backend died", "test log")
		}()
		// Wait briefly for B to publish its degraded status snapshot and enter
		// the callback path before unblocking A's recovery push.
		require.Eventually(t, func() bool {
			return mw.RepoWatchStatuses()["repo-b"].Reason != ""
		}, time.Second, time.Millisecond)
		close(releaseAClear)

		<-aDone
		<-bDone

		stateMu.Lock()
		finalState := pushedDegraded
		stateMu.Unlock()
		assert.Contains(t, finalState, "repo-b",
			"stale recovery callback from repo-a must never leave readiness cleared while repo-b is degraded")
	})

	t.Run("concurrent_stress", func(t *testing.T) {
		mi, configs := setupTwoRepoMultiIndexer(t)
		mw, err := NewMultiWatcher(mi, configs, zap.NewNop())
		require.NoError(t, err)

		var activeA, activeB atomic.Pointer[controllableBackend]
		mw.mu.Lock()
		for _, pair := range []struct {
			w      *Watcher
			active *atomic.Pointer[controllableBackend]
		}{
			{mw.watchers["repo-a"], &activeA},
			{mw.watchers["repo-b"], &activeB},
		} {
			w := pair.w
			active := pair.active
			w.startupBarrierMode = startupBarrierProbeConfirm
			attachAutoProbeDelivery(w, active)
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				b := newControllableBackend(func(ctx context.Context) error {
					close(ready)
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}
		}
		wa := mw.watchers["repo-a"]
		wb := mw.watchers["repo-b"]
		mw.mu.Unlock()

		require.NoError(t, mw.Start())
		t.Cleanup(func() { _ = mw.Stop() })

		var stateMu sync.Mutex
		pushed := ""
		mw.OnDegraded(func(reason string) {
			stateMu.Lock()
			pushed = reason
			stateMu.Unlock()
		})

		for i := range 25 {
			wa.markDegraded(fmt.Sprintf("repo-a degraded %d", i), "test")
			wb.clearDegraded()

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				wa.clearDegraded()
			}()
			go func() {
				defer wg.Done()
				wb.markDegraded(fmt.Sprintf("repo-b degraded %d", i), "test")
			}()
			wg.Wait()

			stateMu.Lock()
			got := pushed
			stateMu.Unlock()
			require.Contains(t, got, "repo-b",
				"iteration %d: final pushed readiness must report repo-b degradation, got %q", i, got)
		}
	})
}

// TestWatcherPromotion_DarwinSucceedsDuringActiveQueuedMutations proves in
// synctest (running cross-platform via startupBarrierDarwinMarkers) that active
// poller-era edits (EnqueueFileMutation, EnqueueToolMutation, and
// EnqueueFileMutations) in w.pending / w.pendingGeneration do NOT starve Darwin
// background promotion, while initial Start still enforces the strict idle check.
func TestWatcherPromotion_DarwinSucceedsDuringActiveQueuedMutations(t *testing.T) {
	t.Run("promotion_ignores_non_native_pending_mutations", func(t *testing.T) {
		dir := canonicalTempRoot(t)
		fileA := filepath.Join(dir, "a.go")
		fileB := filepath.Join(dir, "b.go")
		writeTestFile(t, fileA, "package sample\n\nfunc BeforeA() {}\n")
		writeTestFile(t, fileB, "package sample\n\nfunc BeforeB() {}\n")

		g := graph.New()
		registry := parser.NewRegistry()
		registry.Register(languages.NewGoExtractor())
		idx := New(g, registry, config.Default().Index, zap.NewNop())
		idx.search = search.NewNull()
		_, err := idx.Index(dir)
		require.NoError(t, err)

		synctest.Test(t, func(t *testing.T) {
			w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 250}, zap.NewNop())
			require.NoError(t, err)
			w.startupBarrierMode = startupBarrierDarwinMarkers
			w.backendReadyTimeout = 200 * time.Millisecond
			w.nativeRetryInitialDelay = 200 * time.Millisecond
			w.nativeRetryMaxDelay = 400 * time.Millisecond
			w.nativeRetryJitterFn = noJitter

			var allowLive atomic.Bool
			var active atomic.Pointer[controllableBackend]
			var fileTicket, toolTicket *MutationTicket
			w.initialReplayProbeWritten = func(marker string) {
				// Actively enqueue non-native edits while the Darwin promotion
				// barrier is running so w.pending and w.pendingGeneration are
				// both non-empty when the barrier completes.
				writeTestFile(t, fileA, "package sample\n\nfunc EditedViaFileMutation() {}\n")
				var enqErr error
				fileTicket, enqErr = w.EnqueueFileMutation(context.Background(), fileA)
				require.NoError(t, enqErr)

				writeTestFile(t, fileB, "package sample\n\nfunc EditedViaToolMutation() {}\n")
				toolTicket, enqErr = w.EnqueueToolMutation(context.Background(), fileB)
				require.NoError(t, enqErr)

				if b := active.Load(); b != nil {
					b.events <- fswatcher.WatchEvent{
						Path:  marker,
						Types: []fswatcher.EventType{fswatcher.EventCreate, fswatcher.EventRemove},
					}
				}
			}
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				b := newControllableBackend(func(ctx context.Context) error {
					if allowLive.Load() {
						close(ready)
					}
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}

			retryCh := make(chan error, 4)
			w.nativeRetryHook = func(_ int, err error) { retryCh <- err }

			require.NoError(t, w.Start([]string{dir}))
			t.Cleanup(func() { _ = w.Stop() })
			require.Equal(t, WatchModePoller, w.WatchStatus().Mode)

			allowLive.Store(true)
			require.NoError(t, <-retryCh,
				"Darwin promotion must succeed on attempt 1 even while poller-era edits inhabit w.pending")
			synctest.Wait()

			assert.Equal(t, WatchModeLive, w.WatchStatus().Mode)
			assert.False(t, w.WatchStatus().PollerFallback)
			assert.Empty(t, w.DegradedReason())

			require.NotNil(t, fileTicket)
			require.NotNil(t, toolTicket)
			resA := <-fileTicket.Done
			resB := <-toolTicket.Done
			require.NoError(t, resA.Err)
			require.NoError(t, resB.Err)
			synctest.Wait()

			assert.NotEmpty(t, g.FindNodesByName("EditedViaFileMutation"))
			assert.NotEmpty(t, g.FindNodesByName("EditedViaToolMutation"))
		})
	})

	t.Run("initial_start_still_rejects_queued_mutations", func(t *testing.T) {
		dir := canonicalTempRoot(t)
		filePath := filepath.Join(dir, "main.go")
		writeTestFile(t, filePath, "package sample\n\nfunc Init() {}\n")

		g := graph.New()
		registry := parser.NewRegistry()
		registry.Register(languages.NewGoExtractor())
		idx := New(g, registry, config.Default().Index, zap.NewNop())
		idx.search = search.NewNull()
		_, err := idx.Index(dir)
		require.NoError(t, err)

		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 500}, zap.NewNop())
		require.NoError(t, err)
		fake := newStartupBarrierFakeWatcher()
		w.fsw = fake
		w.initialReplayProbeWritten = func(marker string) {
			_, enqErr := w.EnqueueFileMutation(context.Background(), filePath)
			require.NoError(t, enqErr)
			fake.events <- fswatcher.WatchEvent{
				Path:  marker,
				Types: []fswatcher.EventType{fswatcher.EventCreate},
			}
		}

		err = w.reconcileInitialReplayThroughMarkers([]string{dir}, time.Second)
		require.ErrorIs(t, err, errStartupBarrierIncomplete)
		require.ErrorContains(t, err, "left queued mutations")
		w.degradedNoFsnotify = true
		require.NoError(t, w.Stop())
	})

	t.Run("promotion_distinguishes_non_native_set_vs_native_mutation", func(t *testing.T) {
		dir := canonicalTempRoot(t)
		fileA := filepath.Join(dir, "a.go")
		fileB := filepath.Join(dir, "b.go")
		writeTestFile(t, fileA, "package sample\n\nfunc A() {}\n")
		writeTestFile(t, fileB, "package sample\n\nfunc B() {}\n")

		g := graph.New()
		registry := parser.NewRegistry()
		registry.Register(languages.NewGoExtractor())
		idx := New(g, registry, config.Default().Index, zap.NewNop())
		idx.search = search.NewNull()
		_, err := idx.Index(dir)
		require.NoError(t, err)

		// 1. Multi-file EnqueueFileMutations (non-native storm set) must NOT block promotion.
		w, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 500}, zap.NewNop())
		require.NoError(t, err)
		fake := newStartupBarrierFakeWatcher()
		blockStorm := make(chan struct{})
		w.stormBeforeLock = func() { <-blockStorm }
		w.initialReplayProbeWritten = func(marker string) {
			_, enqErr := w.EnqueueFileMutations(context.Background(), []string{fileA, fileB})
			require.NoError(t, enqErr)
			fake.events <- fswatcher.WatchEvent{
				Path:  marker,
				Types: []fswatcher.EventType{fswatcher.EventCreate},
			}
		}
		err = w.reconcileInitialReplayThroughMarkersFrom(fake, []string{dir}, time.Second, true)
		require.NoError(t, err, "non-native multi-file EnqueueFileMutations must not block Darwin promotion")
		close(blockStorm)
		w.degradedNoFsnotify = true
		require.NoError(t, w.Stop())

		// 2. Native-originated queued mutation MUST still be caught even during promotion.
		w2, err := NewWatcher(idx, config.WatchConfig{Enabled: false, DebounceMs: 500}, zap.NewNop())
		require.NoError(t, err)
		fake2 := newStartupBarrierFakeWatcher()
		w2.initialReplayProbeWritten = func(marker string) {
			w2.scheduleNativeEvent(fileA, ChangeModified)
			fake2.events <- fswatcher.WatchEvent{
				Path:  marker,
				Types: []fswatcher.EventType{fswatcher.EventCreate},
			}
		}
		err = w2.reconcileInitialReplayThroughMarkersFrom(fake2, []string{dir}, time.Second, true)
		require.ErrorIs(t, err, errStartupBarrierIncomplete)
		require.ErrorContains(t, err, "left queued mutations")
		w2.degradedNoFsnotify = true
		require.NoError(t, w2.Stop())
	})
}

// TestNewPoller_BoundsHungGitRevParse verifies that newPoller bounds `git
// rev-parse HEAD` with a context timeout (default 2–5s) so a hung git
// subprocess can never block poller creation indefinitely.
func TestNewPoller_BoundsHungGitRevParse(t *testing.T) {
	assert.GreaterOrEqual(t, defaultPollerHeadSHATimeout, 2*time.Second)
	assert.LessOrEqual(t, defaultPollerHeadSHATimeout, 5*time.Second)

	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake git binary")
	}
	binDir := t.TempDir()
	fakeGit := filepath.Join(binDir, "git")
	require.NoError(t, os.WriteFile(fakeGit, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	dir := t.TempDir()
	idx := newTestIndexer(graph.New())
	idx.SetRootPath(dir)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: false}, zap.NewNop())
	require.NoError(t, err)
	w.pollerHeadSHATimeout = 100 * time.Millisecond

	start := time.Now()
	p := newPoller(w, idx, zap.NewNop())
	elapsed := time.Since(start)
	require.NotNil(t, p)
	assert.Empty(t, p.lastSHA, "timed-out git rev-parse should leave lastSHA empty")
	assert.Less(t, elapsed, 2*time.Second, "newPoller must abort hung git rev-parse at the context timeout (took %s)", elapsed)
}

// TestMultiWatcher_RepoWatchStatusesNonBlockingDuringBlockedStart proves that
// RepoWatchStatuses() and Watcher.WatchStatus() are completely lock-free and
// return immediately (< 50ms) even while MultiWatcher.Start or AddRepoContext
// is actively blocked inside a Watcher.Start readiness barrier holding mw.mu.
func TestMultiWatcher_RepoWatchStatusesNonBlockingDuringBlockedStart(t *testing.T) {
	t.Run("during_AddRepoContext", func(t *testing.T) {
		mw, mi, _, _ := setupMultiWatcherTest(t)
		var activeA, activeB atomic.Pointer[controllableBackend]
		mw.mu.Lock()
		for _, pair := range []struct {
			w      *Watcher
			active *atomic.Pointer[controllableBackend]
		}{
			{mw.watchers["repo-a"], &activeA},
			{mw.watchers["repo-b"], &activeB},
		} {
			attachAutoProbeDelivery(pair.w, pair.active)
			active := pair.active
			pair.w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				b := newControllableBackend(func(ctx context.Context) error {
					close(ready)
					<-ctx.Done()
					return ctx.Err()
				})
				active.Store(b)
				return b, nil
			}
		}
		mw.mu.Unlock()

		require.NoError(t, mw.Start())
		t.Cleanup(func() { _ = mw.Stop() })

		// Track a third repo and block its AddRepoContext inside Watcher.Start
		// while mw.mu is held.
		repoCDir := canonicalTempRoot(t)
		writeTestFile(t, filepath.Join(repoCDir, "c.go"), "package c\n\nfunc C() {}\n")
		res, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoCDir})
		require.NoError(t, err)

		enteredBarrier := make(chan struct{})
		releaseBarrier := make(chan struct{})
		var activeC atomic.Pointer[controllableBackend]
		mw.mu.Lock()
		mw.onWatcherCreated = func(prefix string, w *Watcher) {
			if prefix != res.RepoPrefix {
				return
			}
			w.backendReadyTimeout = 10 * time.Second
			attachAutoProbeDelivery(w, &activeC)
			w.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
				b := newControllableBackend(func(ctx context.Context) error {
					close(enteredBarrier)
					select {
					case <-releaseBarrier:
						close(ready)
					case <-ctx.Done():
						return ctx.Err()
					}
					<-ctx.Done()
					return ctx.Err()
				})
				activeC.Store(b)
				return b, nil
			}
		}
		mw.mu.Unlock()

		addDone := make(chan error, 1)
		go func() {
			addDone <- mw.AddRepoContext(context.Background(), res.RepoPrefix, config.WatchConfig{Enabled: false, DebounceMs: 10})
		}()

		<-enteredBarrier

		// AddRepoContext is now actively holding mw.mu inside Watcher.Start.
		// RepoWatchStatuses() must return immediately (< 50ms) without blocking!
		start := time.Now()
		statuses := mw.RepoWatchStatuses()
		elapsed := time.Since(start)
		assert.Less(t, elapsed, 50*time.Millisecond,
			"RepoWatchStatuses() must not block on mw.mu while AddRepoContext is inside Watcher.Start")
		assert.Equal(t, WatchModeLive, statuses["repo-a"].Mode)
		assert.Equal(t, WatchModeLive, statuses["repo-b"].Mode)

		close(releaseBarrier)
		require.NoError(t, <-addDone)

		after := mw.RepoWatchStatuses()
		assert.Equal(t, WatchModeLive, after[res.RepoPrefix].Mode)
	})

	t.Run("during_MultiWatcher_Start", func(t *testing.T) {
		mw, _, _, _ := setupMultiWatcherTest(t)
		enteredBarrier := make(chan struct{})
		releaseBarrier := make(chan struct{})
		var activeA, activeB atomic.Pointer[controllableBackend]

		mw.mu.Lock()
		wa := mw.watchers["repo-a"]
		wb := mw.watchers["repo-b"]
		wa.backendReadyTimeout = 10 * time.Second
		attachAutoProbeDelivery(wa, &activeA)
		wa.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			b := newControllableBackend(func(ctx context.Context) error {
				close(enteredBarrier)
				select {
				case <-releaseBarrier:
					close(ready)
				case <-ctx.Done():
					return ctx.Err()
				}
				<-ctx.Done()
				return ctx.Err()
			})
			activeA.Store(b)
			return b, nil
		}
		attachAutoProbeDelivery(wb, &activeB)
		wb.newBackendWithReady = func(ready chan struct{}, _ ...fswatcher.WatcherOpt) (fswatcher.Watcher, error) {
			b := newControllableBackend(func(ctx context.Context) error {
				close(ready)
				<-ctx.Done()
				return ctx.Err()
			})
			activeB.Store(b)
			return b, nil
		}
		mw.mu.Unlock()

		startDone := make(chan error, 1)
		go func() { startDone <- mw.Start() }()

		<-enteredBarrier

		callStart := time.Now()
		_ = mw.RepoWatchStatuses()
		assert.Less(t, time.Since(callStart), 50*time.Millisecond,
			"RepoWatchStatuses() must not block while MultiWatcher.Start is in flight")

		close(releaseBarrier)
		require.NoError(t, <-startDone)
		t.Cleanup(func() { _ = mw.Stop() })

		after := mw.RepoWatchStatuses()
		assert.Len(t, after, 2)
		assert.Equal(t, WatchModeLive, after["repo-a"].Mode)
		assert.Equal(t, WatchModeLive, after["repo-b"].Mode)
	})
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
// is non-canonical while FSEvents emits the resolved path, the barrier still
// matches its own marker by unique basename.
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
				return
			}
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
		reported := canonicalTempRoot(t)
		w.watchRoots.Store(&[]watchRoot{{registered: dir, reported: reported}})
		var nested string
		w.confirmProbeWritten = func(probe string) {
			nested = filepath.Join(dir, "sub", filepath.Base(probe))
			fake.events <- fswatcher.WatchEvent{Path: nested, Types: []fswatcher.EventType{fswatcher.EventCreate}}
			fake.events <- fswatcher.WatchEvent{
				Path:  filepath.Join(dir, "main.go"),
				Types: []fswatcher.EventType{fswatcher.EventMod},
			}
			fake.events <- fswatcher.WatchEvent{
				Path:  filepath.Join(reported, filepath.Base(probe)),
				Types: []fswatcher.EventType{fswatcher.EventCreate},
			}
		}

		buffered, overflow, err := w.confirmBackendWatchActive(fake, []string{dir}, time.Second)
		require.NoError(t, err)
		assert.False(t, overflow)
		require.Len(t, buffered, 2)
		assert.Equal(t, nested, buffered[0].Path)
		assert.Equal(t, filepath.Join(dir, "main.go"), buffered[1].Path)
	})

	t.Run("timeout_leaves_watcher_done_open", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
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
	})
}
