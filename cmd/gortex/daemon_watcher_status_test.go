package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func TestWatcherFallbackStatusApplyAndRecovery(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	st := daemon.StatusResponse{
		Version: "v0.65.0",
		Ready:   true,
		TrackedRepos: []daemon.TrackedRepoStatus{
			{Prefix: "repo-a", Path: "/work/repo-a", Files: 42, Nodes: 100, Edges: 200},
			{Prefix: "repo-b", Path: "/work/repo-b", Files: 18, Nodes: 50, Edges: 90},
		},
	}

	applyWatcherStatus(&st, map[string]indexer.RepoWatchStatus{
		"repo-a": {
			Prefix:         "repo-a",
			Mode:           indexer.WatchModePoller,
			PollerFallback: true,
			Reason:         "the native file watcher did not become ready within 15s — live edits reach the graph only through the adaptive poller",
			FallbackSince:  now.Add(-2 * time.Minute),
			RetryCount:     2,
			NextRetryAt:    now.Add(4 * time.Minute),
			Retrying:       true,
		},
		"repo-b": {
			Prefix: "repo-b",
			Mode:   indexer.WatchModeLive,
		},
	})

	assert.Equal(t, 1, st.WatcherFallbackRepos)
	assert.Equal(t, "poller", st.TrackedRepos[0].WatchMode)
	assert.True(t, st.TrackedRepos[0].WatcherFallback)
	assert.Contains(t, st.TrackedRepos[0].WatcherFallbackReason, "adaptive poller")
	assert.Equal(t, now.Add(-2*time.Minute).Unix(), st.TrackedRepos[0].WatcherFallbackSinceUnix)
	assert.Equal(t, 2, st.TrackedRepos[0].WatcherRetryCount)
	assert.Equal(t, now.Add(4*time.Minute).Unix(), st.TrackedRepos[0].WatcherNextRetryUnix)

	assert.Equal(t, "live", st.TrackedRepos[1].WatchMode)
	assert.False(t, st.TrackedRepos[1].WatcherFallback)
	assert.Empty(t, st.TrackedRepos[1].WatcherFallbackReason)

	// Once background retry promotes repo-a back to live, re-applying clears
	// every fallback field cleanly.
	applyWatcherStatus(&st, map[string]indexer.RepoWatchStatus{
		"repo-a": {Prefix: "repo-a", Mode: indexer.WatchModeLive},
		"repo-b": {Prefix: "repo-b", Mode: indexer.WatchModeLive},
	})

	assert.Equal(t, 0, st.WatcherFallbackRepos)
	assert.Equal(t, "live", st.TrackedRepos[0].WatchMode)
	assert.False(t, st.TrackedRepos[0].WatcherFallback)
	assert.Empty(t, st.TrackedRepos[0].WatcherFallbackReason)
	assert.Zero(t, st.TrackedRepos[0].WatcherFallbackSinceUnix)
	assert.Zero(t, st.TrackedRepos[0].WatcherRetryCount)
	assert.Zero(t, st.TrackedRepos[0].WatcherNextRetryUnix)
}

func TestWatcherFallbackDaemonStatusRenderingTextAndJSON(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	healthy := daemon.StatusResponse{
		Version:            "v0.65.0",
		PID:                1234,
		Ready:              true,
		EnrichmentComplete: true,
		Health:             &daemon.HealthSnapshot{Status: daemon.HealthStatusOK},
		TrackedRepos: []daemon.TrackedRepoStatus{
			{Prefix: "repo-a", Path: "/work/repo-a", Files: 42, WatchMode: "live"},
		},
	}

	var out bytes.Buffer
	require.NoError(t, renderDaemonStatusTo(&out, healthy, "text"))
	assert.NotContains(t, out.String(), "POLLER")
	assert.NotContains(t, out.String(), "adaptive poller fallback")
	assert.NotContains(t, out.String(), "watcher")

	out.Reset()
	require.NoError(t, renderDaemonStatusTo(&out, healthy, "json"))
	assert.NotContains(t, out.String(), "watcher_fallback")

	// Now render with one repo on adaptive poller fallback and one healthy.
	degraded := daemon.StatusResponse{
		Version:              "v0.65.0",
		PID:                  1234,
		Ready:                true,
		EnrichmentComplete:   true,
		WatcherFallbackRepos: 1,
		Health: &daemon.HealthSnapshot{
			Status: daemon.HealthStatusDegraded,
			Reasons: []daemon.HealthReason{{
				Code:      daemon.HealthReasonWatcherPollerFallback,
				Prefix:    "repo-a",
				Message:   "the native file watcher did not become ready within 15s",
				SinceUnix: now.Add(-time.Minute).Unix(),
			}},
		},
		TrackedRepos: []daemon.TrackedRepoStatus{
			{
				Prefix:                   "repo-a",
				Path:                     "/work/repo-a",
				Files:                    42,
				Nodes:                    100,
				Edges:                    200,
				WatchMode:                "poller",
				WatcherFallback:          true,
				WatcherFallbackReason:    "the native file watcher did not become ready within 15s",
				WatcherFallbackSinceUnix: now.Add(-time.Minute).Unix(),
				WatcherRetryCount:        1,
				WatcherNextRetryUnix:     now.Add(2 * time.Minute).Unix(),
			},
			{
				Prefix:    "repo-b",
				Path:      "/work/repo-b",
				Files:     18,
				Nodes:     50,
				Edges:     90,
				WatchMode: "live",
			},
		},
	}

	out.Reset()
	require.NoError(t, renderDaemonStatusTo(&out, degraded, "text"))
	text := out.String()
	for _, want := range []string{
		"watcher",
		"1 repo on adaptive poller fallback",
		"health: degraded (watcher_poller_fallback repo-a)",
		"POLLER",
		"1 tracked repo is using the adaptive poller fallback",
		"the native file watcher did not become ready within 15s",
		"GORTEX_WATCHER_STARTUP_BARRIER_TIMEOUT",
	} {
		assert.Contains(t, text, want)
	}

	// Verify deterministic retry note rendering.
	out.Reset()
	renderWatcherFallbackWarningAt(&out, degraded.TrackedRepos, now)
	assert.Contains(t, out.String(), "[1 retry, next live-watcher retry in 2m0s]")

	// Verify compact status & TUI state labels.
	assert.Equal(t, "POLLER", repoStateLabel(degraded.TrackedRepos[0]))
	assert.Equal(t, "ok", repoStateLabel(degraded.TrackedRepos[1]))
	assert.Contains(t, repoStatusSuffix(degraded.TrackedRepos[0]), "[poller fallback]")
	assert.Contains(t, repoItemState(degraded.TrackedRepos[0]), "POLLER")
	assert.Empty(t, repoItemState(degraded.TrackedRepos[1]))

	// Verify JSON format preserves structured fields cleanly.
	out.Reset()
	require.NoError(t, renderDaemonStatusTo(&out, degraded, "json"))
	var decoded daemon.StatusResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, 1, decoded.WatcherFallbackRepos)
	require.Len(t, decoded.TrackedRepos, 2)
	assert.Equal(t, "poller", decoded.TrackedRepos[0].WatchMode)
	assert.True(t, decoded.TrackedRepos[0].WatcherFallback)
	assert.Equal(t, 1, decoded.TrackedRepos[0].WatcherRetryCount)
	assert.Equal(t, "live", decoded.TrackedRepos[1].WatchMode)
	assert.False(t, decoded.TrackedRepos[1].WatcherFallback)

	// Plural formatting + failed watcher state.
	out.Reset()
	renderWatcherFallbackWarningAt(&out, []daemon.TrackedRepoStatus{
		{Prefix: "r1", WatcherFallback: true, WatcherFallbackReason: "timed out"},
		{Prefix: "r2", WatcherFallback: true, WatcherFallbackReason: "ENOSPC"},
		{Prefix: "r3", WatchMode: string(indexer.WatchModeFailed), WatcherFallbackReason: "permission denied"},
	}, now)
	assert.Contains(t, out.String(), "2 tracked repos are using the adaptive poller fallback")
	assert.Contains(t, out.String(), "1 tracked repo has no active file watcher")
	assert.Equal(t, "UNWATCHED", repoStateLabel(daemon.TrackedRepoStatus{WatchMode: string(indexer.WatchModeFailed)}))
}

func TestHealthMonitorReportsNonTerminalWatcherPollerFallbackAndClearsOnRecovery(t *testing.T) {
	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	m.dir = ""

	statuses := map[string]indexer.RepoWatchStatus{
		"repo-a": {
			Prefix:         "repo-a",
			Mode:           indexer.WatchModePoller,
			PollerFallback: true,
			Reason:         "backend did not become ready within 15s",
			FallbackSince:  clock.t,
		},
		"repo-b": {
			Prefix: "repo-b",
			Mode:   indexer.WatchModeLive,
		},
	}
	m.setWatchStatuses(func() map[string]indexer.RepoWatchStatus { return statuses })

	snap := m.Snapshot()
	assert.Equal(t, daemon.HealthStatusDegraded, snap.Status)
	require.Equal(t, []string{daemon.HealthReasonWatcherPollerFallback}, reasonCodes(snap))
	assert.Equal(t, "repo-a", snap.Reasons[0].Prefix)
	assert.False(t, snap.Reasons[0].Terminal)
	assert.False(t, snap.Unavailable)

	// Poller fallback must stay non-terminal even past the terminal dwell so
	// /healthz keeps returning 200 OK while the daemon retries live watching.
	clock.advance(2 * healthTerminalDwell)
	snap = m.Snapshot()
	assert.Equal(t, daemon.HealthStatusDegraded, snap.Status)
	assert.False(t, snap.Unavailable)

	h := &healthzState{}
	h.set(m.Snapshot)
	rec := serveHealthz(t, h)
	assert.Equal(t, http.StatusOK, rec.Code)

	// Once promoted back to live, health returns to ok.
	statuses = map[string]indexer.RepoWatchStatus{
		"repo-a": {Prefix: "repo-a", Mode: indexer.WatchModeLive},
		"repo-b": {Prefix: "repo-b", Mode: indexer.WatchModeLive},
	}
	snap = m.Snapshot()
	assert.Equal(t, daemon.HealthStatusOK, snap.Status)
	assert.Empty(t, snap.Reasons)
}

func TestControllerStatusWiresLiveMultiWatcherStatusAndHealth(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoA := filepath.Join(dir, "repo-a")
	require.NoError(t, os.MkdirAll(repoA, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoA, "main.go"), []byte("package a\n\nfunc Hello() {}\n"), 0o644))

	g := graph.New()
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	res, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoA})
	require.NoError(t, err)
	prefix := res.RepoPrefix

	mw, err := indexer.NewMultiWatcher(mi, map[string]config.WatchConfig{
		prefix: {Enabled: false, DebounceMs: 10},
	}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, mw.Start())
	t.Cleanup(func() { _ = mw.Stop() })

	ctrl := &realController{
		graph:         g,
		multiIndexer:  mi,
		configManager: cm,
		health:        newHealthMonitor(context.Background(), g, mi, zap.NewNop()),
		logger:        zap.NewNop(),
	}
	ctrl.ready.Store(true)
	ctrl.enriched.Store(true)
	ctrl.AttachWatcher(mw)
	t.Cleanup(ctrl.StopWatcher)

	st, err := ctrl.Status(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, st.WatcherFallbackRepos)
	require.NotNil(t, st.Health)
	assert.Equal(t, daemon.HealthStatusOK, st.Health.Status)
	require.Len(t, st.TrackedRepos, 1)
	assert.Equal(t, prefix, st.TrackedRepos[0].Prefix)
	assert.Equal(t, "live", st.TrackedRepos[0].WatchMode)
	assert.False(t, st.TrackedRepos[0].WatcherFallback)
}

func TestPermanentSlowMountStatusAndHealthNotDegraded(t *testing.T) {
	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	m.dir = ""

	statuses := map[string]indexer.RepoWatchStatus{
		"wsl-repo": {
			Prefix:         "wsl-repo",
			Mode:           indexer.WatchModePollerPermanent,
			PollerFallback: false,
			Reason:         "slow mount detected — live edits reach the graph through the adaptive poller",
			FallbackSince:  clock.t,
			Retrying:       false,
		},
		"local-repo": {
			Prefix: "local-repo",
			Mode:   indexer.WatchModeLive,
		},
	}
	m.setWatchStatuses(func() map[string]indexer.RepoWatchStatus { return statuses })

	// Permanent slow-mount poller must NOT trigger degraded health or
	// watcher_poller_fallback, even after terminal dwell.
	snap := m.Snapshot()
	assert.Equal(t, daemon.HealthStatusOK, snap.Status)
	assert.Empty(t, snap.Reasons)
	assert.False(t, snap.Unavailable)
	clock.advance(2 * healthTerminalDwell)
	snap = m.Snapshot()
	assert.Equal(t, daemon.HealthStatusOK, snap.Status)
	assert.Empty(t, snap.Reasons)

	// Daemon status must record watch_mode="poller_permanent" without flagging
	// WatcherFallback or printing "(retrying live watcher)".
	st := daemon.StatusResponse{
		Version:            "v0.65.0",
		PID:                1234,
		Ready:              true,
		EnrichmentComplete: true,
		Health:             &snap,
		TrackedRepos: []daemon.TrackedRepoStatus{
			{Prefix: "wsl-repo", Path: "/mnt/c/work/wsl-repo", Files: 30, Nodes: 80, Edges: 120},
			{Prefix: "local-repo", Path: "/work/local-repo", Files: 15, Nodes: 40, Edges: 60},
		},
	}
	applyWatcherStatus(&st, statuses)

	assert.Equal(t, 0, st.WatcherFallbackRepos)
	assert.Equal(t, string(indexer.WatchModePollerPermanent), st.TrackedRepos[0].WatchMode)
	assert.False(t, st.TrackedRepos[0].WatcherFallback)
	assert.Empty(t, st.TrackedRepos[0].WatcherFallbackReason)
	assert.Zero(t, st.TrackedRepos[0].WatcherRetryCount)
	assert.Zero(t, st.TrackedRepos[0].WatcherNextRetryUnix)
	assert.Equal(t, "ok", repoStateLabel(st.TrackedRepos[0]))
	assert.Empty(t, repoItemState(st.TrackedRepos[0]))
	assert.NotContains(t, repoStatusSuffix(st.TrackedRepos[0]), "poller fallback")

	var out bytes.Buffer
	require.NoError(t, renderDaemonStatusTo(&out, st, "text"))
	text := out.String()
	assert.NotContains(t, text, "retrying live watcher")
	assert.NotContains(t, text, "adaptive poller fallback")
	assert.NotContains(t, text, "POLLER")
	assert.NotContains(t, text, "degraded")

	out.Reset()
	require.NoError(t, renderDaemonStatusTo(&out, st, "json"))
	var decoded daemon.StatusResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, 0, decoded.WatcherFallbackRepos)
	assert.Equal(t, "poller_permanent", decoded.TrackedRepos[0].WatchMode)
	assert.False(t, decoded.TrackedRepos[0].WatcherFallback)
}

func TestHealthMonitorSnapshotNonBlockingWhileMultiWatcherStarts(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoA := filepath.Join(dir, "repo-a")
	require.NoError(t, os.MkdirAll(repoA, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoA, "main.go"), []byte("package a\n\nfunc Hello() {}\n"), 0o644))

	g := graph.New()
	cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })
	res, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoA})
	require.NoError(t, err)

	mw, err := indexer.NewMultiWatcher(mi, map[string]config.WatchConfig{
		res.RepoPrefix: {Enabled: false, DebounceMs: 10},
	}, zap.NewNop())
	require.NoError(t, err)

	m := newHealthMonitor(context.Background(), g, mi, zap.NewNop())
	m.dir = ""
	m.setWatchStatuses(mw.RepoWatchStatuses)

	startDone := make(chan error, 1)
	go func() { startDone <- mw.Start() }()

	for range 10 {
		t0 := time.Now()
		_ = m.Snapshot()
		assert.Less(t, time.Since(t0), 50*time.Millisecond)
	}
	require.NoError(t, <-startDone)
	t.Cleanup(func() { _ = mw.Stop() })

	snap := m.Snapshot()
	assert.Equal(t, daemon.HealthStatusOK, snap.Status)
}
