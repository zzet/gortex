package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

const healthGiB = uint64(1) << 30

// fakeHealthClock is a settable clock for the monitor.
type fakeHealthClock struct{ t time.Time }

func (c *fakeHealthClock) now() time.Time          { return c.t }
func (c *fakeHealthClock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newFakeHealthClock() *fakeHealthClock         { return &fakeHealthClock{t: time.Unix(1_700_000_000, 0)} }
func diskUsageOf(total uint64, avail *uint64) func(string) (uint64, uint64, error) {
	return func(string) (uint64, uint64, error) { return total, *avail, nil }
}

func newTestHealthMonitor(clock *fakeHealthClock) *healthMonitor {
	return &healthMonitor{
		now:    clock.now,
		dir:    "/store",
		dwell:  healthTerminalDwell,
		logger: zap.NewNop(),
	}
}

func reasonCodes(snap daemon.HealthSnapshot) []string {
	codes := make([]string, 0, len(snap.Reasons))
	for _, r := range snap.Reasons {
		codes = append(codes, r.Code)
	}
	return codes
}

// Low disk on the store's volume is degraded at once, reads unavailable only
// after it has held for the dwell, and clears only past the hysteresis margin.
func TestHealthMonitorDiskLowThresholdHysteresisAndDwell(t *testing.T) {
	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	total := 100 * healthGiB // threshold 5 GiB (5%), clear margin 1 GiB (1%)
	avail := 10 * healthGiB
	m.diskUsage = diskUsageOf(total, &avail)

	snap := m.Snapshot()
	assert.Equal(t, daemon.HealthStatusOK, snap.Status)
	assert.Empty(t, snap.Reasons)

	clock.advance(healthDiskSampleInterval)
	avail = 4 * healthGiB
	snap = m.Snapshot()
	require.Equal(t, []string{daemon.HealthReasonDiskLow}, reasonCodes(snap))
	assert.Equal(t, daemon.HealthStatusDegraded, snap.Status)
	assert.True(t, snap.Reasons[0].Terminal)
	assert.False(t, snap.Unavailable, "low disk must hold for the dwell before /healthz fails")
	lowSince := snap.Reasons[0].SinceUnix

	clock.advance(healthDiskSampleInterval)
	avail = 5*healthGiB + healthGiB/2 // above the threshold, below threshold + margin
	snap = m.Snapshot()
	require.Equal(t, []string{daemon.HealthReasonDiskLow}, reasonCodes(snap), "it clears only past the margin")
	assert.Equal(t, lowSince, snap.Reasons[0].SinceUnix, "the condition did not restart")

	clock.advance(healthTerminalDwell)
	snap = m.Snapshot()
	assert.True(t, snap.Unavailable, "low disk held for the dwell")

	clock.advance(healthDiskSampleInterval)
	avail = 6 * healthGiB // threshold + margin
	snap = m.Snapshot()
	assert.Equal(t, daemon.HealthStatusOK, snap.Status)
	assert.False(t, snap.Unavailable)

	clock.advance(healthDiskSampleInterval)
	avail = 4 * healthGiB
	snap = m.Snapshot()
	require.Equal(t, []string{daemon.HealthReasonDiskLow}, reasonCodes(snap))
	clock.advance(healthDiskSampleInterval)
	snap = m.Snapshot()
	assert.False(t, snap.Unavailable, "a new low period starts its own dwell")
}

// On a small volume the absolute floors apply: 1 GiB to go low, 512 MiB more
// to clear.
func TestHealthMonitorDiskFloorsOnASmallVolume(t *testing.T) {
	assert.Equal(t, healthGiB, diskLowThreshold(10*healthGiB))
	assert.Equal(t, healthGiB/2, diskLowClearMargin(10*healthGiB))
	assert.Equal(t, 5*healthGiB, diskLowThreshold(100*healthGiB))
	assert.Equal(t, healthGiB, diskLowClearMargin(100*healthGiB))

	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	avail := healthGiB - 1
	m.diskUsage = diskUsageOf(10*healthGiB, &avail)
	require.Equal(t, []string{daemon.HealthReasonDiskLow}, reasonCodes(m.Snapshot()))
	clock.advance(healthDiskSampleInterval)
	avail = healthGiB + healthGiB/4
	require.Equal(t, []string{daemon.HealthReasonDiskLow}, reasonCodes(m.Snapshot()))
	clock.advance(healthDiskSampleInterval)
	avail = healthGiB + healthGiB/2
	assert.Empty(t, m.Snapshot().Reasons)
}

// The disk is sampled at most once per interval, however often health is
// polled.
func TestHealthMonitorSamplesDiskAtMostOncePerInterval(t *testing.T) {
	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	calls := 0
	m.diskUsage = func(string) (uint64, uint64, error) {
		calls++
		return 100 * healthGiB, 50 * healthGiB, nil
	}
	for i := 0; i < 10; i++ {
		m.Snapshot()
	}
	assert.Equal(t, 1, calls)
	clock.advance(healthDiskSampleInterval)
	m.Snapshot()
	assert.Equal(t, 2, calls)
}

func TestHealthMonitorResolvesStoreVolumeBeforePolling(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	store, err := store_sqlite.Open(filepath.Join(dir, "graph.sqlite"))
	require.NoError(t, err)
	monitor := newHealthMonitor(t.Context(), store, nil, zap.NewNop())
	require.NoError(t, store.Close())

	var sampled string
	monitor.diskUsage = func(path string) (uint64, uint64, error) {
		sampled = path
		return 100 * healthGiB, 0, nil
	}
	assert.Equal(t, []string{daemon.HealthReasonDiskLow}, reasonCodes(monitor.Snapshot()))
	assert.Equal(t, dir, sampled)
}

// A volume that cannot be measured reports nothing: health never fails
// closed on a probe it could not make.
func TestHealthMonitorUnknownDiskReportsNothing(t *testing.T) {
	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	m.diskUsage = func(string) (uint64, uint64, error) { return 0, 0, errors.New("statfs failed") }
	assert.Equal(t, daemon.HealthStatusOK, m.Snapshot().Status)

	called := false
	m = newTestHealthMonitor(clock)
	m.dir = ""
	m.diskUsage = func(string) (uint64, uint64, error) { called = true; return 100 * healthGiB, 0, nil }
	assert.Equal(t, daemon.HealthStatusOK, m.Snapshot().Status)
	assert.False(t, called, "no store directory, no probe")

	var nilMonitor *healthMonitor
	assert.Equal(t, daemon.HealthStatusOK, nilMonitor.Snapshot().Status)
}

// A repository whose load failed is a terminal reason measured from when it
// failed; a prefix collision is degraded but never terminal; a ready
// repository reports nothing.
func TestHealthMonitorReportsFailedRepositoryLoads(t *testing.T) {
	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	m.dir = ""
	loads := []indexer.RepoLoad{
		{Root: "/r/ok", Prefix: "ok", State: indexer.RepoLoadReady, Since: clock.t},
		{Root: "/r/full", Prefix: "full", State: indexer.RepoLoadFailed, Reason: "indexing /r/full: disk I/O error", Since: clock.t},
		{Root: "/r/twin", Prefix: "twin", State: indexer.RepoLoadFailed, Reason: "prefix_collision: taken",
			ErrorCode: daemon.ErrPrefixCollision, Since: clock.t.Add(-time.Hour)},
	}
	m.repoLoads = func() []indexer.RepoLoad { return loads }

	snap := m.Snapshot()
	assert.Equal(t, daemon.HealthStatusDegraded, snap.Status)
	require.Equal(t, []string{daemon.HealthReasonRepoFailed, daemon.HealthReasonRepoPrefixCollision}, reasonCodes(snap))
	failed, collision := snap.Reasons[0], snap.Reasons[1]
	assert.Equal(t, "full", failed.Prefix)
	assert.Contains(t, failed.Message, "disk I/O error")
	assert.True(t, failed.Terminal)
	assert.False(t, collision.Terminal)
	assert.False(t, snap.Unavailable, "an old collision is never terminal, and the failure is new")

	clock.advance(healthTerminalDwell)
	assert.True(t, m.Snapshot().Unavailable, "the failure held for the dwell")

	loads[1].State, loads[1].Reason = indexer.RepoLoadReady, ""
	snap = m.Snapshot()
	assert.Equal(t, []string{daemon.HealthReasonRepoPrefixCollision}, reasonCodes(snap))
	assert.False(t, snap.Unavailable, "a repository indexed again clears its reason")
}

type fakeRecoveryStopped []recoveryStoppedRepo

func (f fakeRecoveryStopped) RecoveryStoppedRepos() []recoveryStoppedRepo { return f }

// The recovery source, once wired, reports degraded but not terminal.
func TestHealthMonitorReportsRecoveryStopped(t *testing.T) {
	clock := newFakeHealthClock()
	m := newTestHealthMonitor(clock)
	m.dir = ""
	m.recovery = fakeRecoveryStopped{{Prefix: "big", Summary: "automatic recovery stopped", Since: clock.t.Add(-time.Hour)}}
	snap := m.Snapshot()
	require.Equal(t, []string{daemon.HealthReasonRecoveryStopped}, reasonCodes(snap))
	assert.Equal(t, "big", snap.Reasons[0].Prefix)
	assert.False(t, snap.Reasons[0].Terminal)
	assert.False(t, snap.Unavailable)
}

func serveHealthz(t *testing.T, h *healthzState) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.serve(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	return rec
}

// /healthz keeps its body byte-for-byte until a terminal reason has held for
// the dwell, then answers 503 with reason codes only.
func TestHealthzAnswers503OnlyForAHeldTerminalReason(t *testing.T) {
	var unset healthzState
	rec := serveHealthz(t, &unset)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, healthzOKBody, rec.Body.String())

	snap := daemon.HealthSnapshot{Status: daemon.HealthStatusDegraded, Reasons: []daemon.HealthReason{
		{Code: daemon.HealthReasonRepoFailed, Prefix: "secret-repo", Message: "indexing /home/user/secret: disk I/O error", Terminal: true},
		{Code: daemon.HealthReasonRepoFailed, Prefix: "other", Message: "x", Terminal: true},
		{Code: daemon.HealthReasonRepoPrefixCollision, Prefix: "twin", Message: "taken"},
	}}
	h := &healthzState{}
	h.set(func() daemon.HealthSnapshot { return snap })
	rec = serveHealthz(t, h)
	assert.Equal(t, http.StatusOK, rec.Code, "degraded but not yet held: still live")
	assert.Equal(t, healthzOKBody, rec.Body.String())

	snap.Unavailable = true
	rec = serveHealthz(t, h)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var body struct {
		Status  string `json:"status"`
		Reasons []struct {
			Code string `json:"code"`
		} `json:"reasons"`
		Transport string `json:"transport"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, daemon.HealthStatusUnavailable, body.Status)
	assert.Equal(t, "streamable-http", body.Transport)
	require.Len(t, body.Reasons, 1, "terminal codes only, each once")
	assert.Equal(t, daemon.HealthReasonRepoFailed, body.Reasons[0].Code)
	for _, leak := range []string{"secret", "/home", "disk I/O", "twin"} {
		assert.NotContains(t, rec.Body.String(), leak, "the unauthenticated probe must not name repositories or paths")
	}

	h.set(nil)
	rec = serveHealthz(t, h)
	assert.Equal(t, http.StatusOK, rec.Code)
}

// The mounted /healthz route reads the source the daemon sets on the surface.
func TestStreamableHealthzRouteReadsTheDaemonsHealth(t *testing.T) {
	surface := buildDaemonStreamableHandler(&capturingDispatcher{identities: make(chan daemon.ProxyIdentity, 1)},
		daemon.NewSessionRegistry(), nil, zap.NewNop(), nil)
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		surface.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/healthz", nil))
		return rec
	}
	rec := get()
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, healthzOKBody, rec.Body.String())

	surface.SetHealthSource(func() daemon.HealthSnapshot {
		return daemon.HealthSnapshot{Status: daemon.HealthStatusDegraded, Unavailable: true,
			Reasons: []daemon.HealthReason{{Code: daemon.HealthReasonDiskLow, Terminal: true}}}
	})
	rec = get()
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"disk_low"`)
}

// daemon status names a failed load as FAILED with its reason, instead of
// "not indexed". A missing path and a prefix collision keep their own state.
func TestStatusRowsNameAFailedLoad(t *testing.T) {
	rows := []daemon.TrackedRepoStatus{
		{Prefix: "full", Path: "/r/full", Unloaded: true, Loading: true},
		{Prefix: "gone", Path: "/r/gone", Unloaded: true, Missing: true},
		{Prefix: "twin", Path: "/r/twin", Unloaded: true},
		{Prefix: "ok", Path: "/r/ok"},
	}
	loads := map[string]indexer.RepoLoad{
		"/r/full": {Root: "/r/full", State: indexer.RepoLoadFailed, Reason: "indexing /r/full: disk I/O error"},
		"/r/gone": {Root: "/r/gone", State: indexer.RepoLoadFailed, Reason: "gone"},
		"/r/twin": {Root: "/r/twin", State: indexer.RepoLoadFailed, ErrorCode: daemon.ErrPrefixCollision},
		"/r/ok":   {Root: "/r/ok", State: indexer.RepoLoadReady},
	}
	for i := range rows {
		markFailedRepoLoad(&rows[i], loads[rows[i].Path])
	}
	assert.Equal(t, daemon.RepoStateFailed, rows[0].State)
	assert.Contains(t, rows[0].StateReason, "disk I/O error")
	assert.False(t, rows[0].Loading)
	assert.Equal(t, "FAILED", repoStateLabel(rows[0]))
	assert.Empty(t, rows[1].State)
	assert.Equal(t, "MISSING", repoStateLabel(rows[1]))
	assert.Empty(t, rows[2].State)
	assert.Empty(t, rows[3].State)

	var out bytes.Buffer
	renderRepoLoadFailureWarning(&out, rows)
	assert.Contains(t, out.String(), "1 tracked repo failed to load")
	assert.Contains(t, out.String(), "disk I/O error")
	assert.NotContains(t, out.String(), "gone")
}

// The status text shows a degraded daemon on one line, with the low-disk
// figures.
func TestStatusRendersDegradedHealth(t *testing.T) {
	var out bytes.Buffer
	renderDaemonHealth(&out, daemon.StatusResponse{})
	renderDaemonHealth(&out, daemon.StatusResponse{Health: &daemon.HealthSnapshot{Status: daemon.HealthStatusOK}})
	assert.Empty(t, out.String(), "a healthy daemon prints nothing")

	renderDaemonHealth(&out, daemon.StatusResponse{Health: &daemon.HealthSnapshot{
		Status: daemon.HealthStatusDegraded, Unavailable: true,
		Reasons: []daemon.HealthReason{
			{Code: daemon.HealthReasonDiskLow, Message: "800 MiB free of 20 GiB", Terminal: true},
			{Code: daemon.HealthReasonRepoFailed, Prefix: "full", Terminal: true},
		},
	}})
	text := out.String()
	assert.True(t, strings.HasPrefix(text, "health: degraded (disk_low, repo_failed full); /healthz answers 503"), text)
	assert.Contains(t, text, "800 MiB free of 20 GiB")
}
