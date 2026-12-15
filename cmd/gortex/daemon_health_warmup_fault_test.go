package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/server"
)

// Issue #1820: a cold first index that hit a full volume left the repository
// "not indexed" while /healthz stayed 200, so a supervisor saw a healthy
// daemon that was not serving the repository.
//
// The fault is a storage failure raised as a panic from the store while the
// repository's first index runs during warmup, the shape a SQLITE_FULL write
// takes. Warmup recovers it per repository. Every surface must then tell the
// truth: daemon status lists the repository as failed with the reason,
// /v1/health reads degraded (and still answers 200), and /healthz answers 503
// once the failure has held for the dwell.
func TestWarmupStorageFailureMakesHealthReportTheFailedRepository(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	f := newWarmupWALRetryFixture(t, "full", "fine")
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		if entry.Path == f.repos["full"] {
			panic(&store_sqlite.StorageError{})
		}
		return real(ctx)
	})

	runWarmup(t, context.Background(), f)

	load, ok := f.mi.RepoLoadFor(f.repos["full"])
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadFailed, load.State, "reason: %s", load.Reason)
	require.Contains(t, load.Reason, "storage operation failed")
	fine, ok := f.mi.RepoLoadFor(f.repos["fine"])
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadReady, fine.State, "the other repository still loads: %s", fine.Reason)

	clock := newFakeHealthClock()
	clock.t = time.Now()
	monitor := newHealthMonitor(t.Context(), f.g, f.mi, zap.NewNop())
	monitor.now = clock.now
	monitor.diskUsage = func(string) (uint64, uint64, error) { return 100 * healthGiB, 50 * healthGiB, nil }
	controller := &realController{graph: f.g, multiIndexer: f.mi, configManager: f.state.configManager, health: monitor}

	// daemon status: FAILED with the reason, and the health block.
	status, err := controller.Status(context.Background())
	require.NoError(t, err)
	var row *daemon.TrackedRepoStatus
	for i := range status.TrackedRepos {
		if status.TrackedRepos[i].Path == f.repos["full"] {
			row = &status.TrackedRepos[i]
		}
	}
	require.NotNil(t, row, "the failed repository must stay in the status inventory: %+v", status.TrackedRepos)
	assert.Equal(t, daemon.RepoStateFailed, row.State)
	assert.Contains(t, row.StateReason, "storage operation failed")
	assert.Equal(t, "FAILED", repoStateLabel(*row))
	require.NotNil(t, status.Health)
	assert.Equal(t, daemon.HealthStatusDegraded, status.Health.Status)
	assert.Equal(t, []string{daemon.HealthReasonRepoFailed}, reasonCodes(*status.Health))

	// /v1/health: degraded with the reason, still 200.
	v1 := server.NewHandler(mcpserver.NewMCPServer("gortex-test", "0.0.1-test"), f.g, "0.0.1-test", zap.NewNop())
	v1.SetHealthSource(controller.healthSnapshot)
	rec := httptest.NewRecorder()
	v1.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var health server.HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &health))
	assert.Equal(t, daemon.HealthStatusDegraded, health.Status)
	require.Len(t, health.Reasons, 1)
	assert.Equal(t, daemon.HealthReasonRepoFailed, health.Reasons[0].Code)
	assert.Equal(t, load.Prefix, health.Reasons[0].Prefix)

	// /healthz: still live until the failure has held for the dwell, then 503.
	healthz := &healthzState{}
	healthz.set(controller.healthSnapshot)
	assert.Equal(t, http.StatusOK, serveHealthz(t, healthz).Code)
	clock.advance(healthTerminalDwell + time.Second)
	assert.Equal(t, http.StatusServiceUnavailable, serveHealthz(t, healthz).Code)
}
