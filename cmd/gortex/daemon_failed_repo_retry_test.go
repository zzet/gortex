package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/query"
)

// A startup reconcile refused by WAL pressure on both warmup attempts ends
// failed. While failed, a graph call reports non-retryable repo_unavailable
// (never discovery_pending) and FileCoverage reports failed so the hook allows
// native reads. The background retry loop then retries until the pressure
// clears and the repository ends ready, serving graph reads in place.
func TestFailedRepoRetryRecoversAfterWALPressure(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	var mu sync.Mutex
	calls := 0
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		mu.Lock()
		calls = call
		mu.Unlock()
		if call <= 3 {
			return "reconcile", walRefusal(entry)
		}
		return real(ctx)
	})

	runWarmup(t, context.Background(), f)

	repoPath := f.repos["repo"]
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadFailed, load.State)
	require.Contains(t, load.Reason, store_sqlite.ErrWarmupWALPressure.Error())

	// While failed, FileCoverage reports RepoState=failed and Covered=false so
	// native reads are allowed, and MCP reports non-retryable repo_unavailable.
	ctrl := &realController{
		graph:         f.g,
		multiIndexer:  f.mi,
		configManager: f.state.configManager,
		logger:        zap.NewNop(),
	}
	cov, err := ctrl.FileCoverage(t.Context(), daemon.FileCoverageParams{Path: filepath.Join(repoPath, "main.go")})
	require.NoError(t, err)
	assert.Equal(t, daemon.RepoStateFailed, cov.RepoState)
	assert.False(t, cov.Covered)

	srv := gortexmcp.NewServer(query.NewEngine(f.g), f.g, nil, nil, zap.NewNop(), nil, gortexmcp.MultiRepoOptions{
		MultiIndexer: f.mi, ConfigManager: f.state.configManager,
	})
	disp := newMCPDispatcher(srv, f.mi, zap.NewNop())
	sess := &daemon.Session{ID: "failed-retry-test", CWD: repoPath}
	frame, err := buildToolCallFrame(1, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": filepath.Join(repoPath, "main.go")},
	})
	require.NoError(t, err)
	reply := dispatchJSON(t, disp, sess, string(frame))
	data := errorData(t, reply)
	assert.Equal(t, "repo_unavailable", data["error_code"])
	assert.Equal(t, false, data["retryable"])
	assert.Equal(t, "failed", data["state"])

	// Background retry runs with short test delays: attempt 3 fails again (staying
	// failed), attempt 4 succeeds and transitions the repo to ready.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond, 5 * time.Millisecond})

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	assert.Equal(t, 4, gotCalls, "warmup tried twice, background loop failed once more, then succeeded")

	load, ok = f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadReady, load.State, "reason: %s", load.Reason)
	assert.NotNil(t, f.mi.GetMetadata("repo"))

	// Now graph reads succeed in place.
	reply = dispatchJSON(t, disp, sess, string(frame))
	assert.NotContains(t, reply, "error", "recovered repo must serve graph reads")
	assert.Contains(t, toolResultText(t, reply), "package a")
}

// A background retry that panics must not take the daemon down. The load ends
// failed with the panic as its reason and the loop stops retrying it, so a
// deterministic crash is not repeated every minute for the process lifetime.
func TestFailedRepoRetryRecoversPanicAndStopsRetrying(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	var mu sync.Mutex
	calls := 0
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		mu.Lock()
		calls = call
		mu.Unlock()
		if call <= 2 {
			return "reconcile", walRefusal(entry)
		}
		panic("injected load crash")
	})

	runWarmup(t, context.Background(), f)
	repoPath := f.repos["repo"]
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadFailed, load.State)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, nil, zap.NewNop(), []time.Duration{time.Millisecond})
	require.NoError(t, ctx.Err(), "the loop must return once the only failed load crashed")

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	assert.Equal(t, 3, gotCalls, "two warmup attempts, then one retry that crashed")
	load, ok = f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadFailed, load.State)
	assert.Contains(t, load.Reason, "injected load crash")
	assert.True(t, load.RetryStopped, "crashed load must mark retries stopped so guidance stops promising a retry")
	assert.NotContains(t, gortexmcp.RepoUnavailableSuggestion(load), "will retry")
}

// Non-transient failures (e.g. parse/permission errors) stop after
// maxNonTransientRepoRetries attempts instead of retrying every minute forever,
// and guidance stops promising another background retry.
func TestFailedRepoRetryBoundsNonTransientFailures(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	var mu sync.Mutex
	calls := 0
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		mu.Lock()
		calls = call
		mu.Unlock()
		return "track", errors.New("permission denied reading tree")
	})

	runWarmup(t, context.Background(), f)
	repoPath := f.repos["repo"]
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadFailed, load.State)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, nil, zap.NewNop(), []time.Duration{time.Millisecond})
	require.NoError(t, ctx.Err(), "the loop must exit after bounding non-transient failures")

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	assert.Equal(t, 1+maxNonTransientRepoRetries, gotCalls, "one warmup attempt plus bounded background retries")
	load, ok = f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadFailed, load.State)
	assert.True(t, load.RetryStopped)
	assert.NotContains(t, gortexmcp.RepoUnavailableSuggestion(load), "will retry")

	// Daemon status, ControlProbe, FileCoverage, and DirCoverage must all carry
	// RetryStopped=true so hooks stop promising a background retry.
	ctrl := &realController{
		graph:         f.g,
		multiIndexer:  f.mi,
		configManager: f.state.configManager,
		logger:        zap.NewNop(),
	}
	st, err := ctrl.Status(t.Context())
	require.NoError(t, err)
	require.Len(t, st.TrackedRepos, 1)
	assert.Equal(t, daemon.RepoStateFailed, st.TrackedRepos[0].LoadState)
	assert.True(t, st.TrackedRepos[0].RetryStopped, "daemon status must carry RetryStopped")

	probe, err := ctrl.Probe(t.Context())
	require.NoError(t, err)
	require.Len(t, probe.TrackedRepos, 1)
	assert.Equal(t, daemon.RepoStateFailed, probe.TrackedRepos[0].State)
	assert.True(t, probe.TrackedRepos[0].RetryStopped, "ControlProbe must carry RetryStopped")

	fc, err := ctrl.FileCoverage(t.Context(), daemon.FileCoverageParams{Path: filepath.Join(repoPath, "main.go")})
	require.NoError(t, err)
	assert.Equal(t, daemon.RepoStateFailed, fc.RepoState)
	assert.True(t, fc.RetryStopped, "FileCoverage must carry RetryStopped")

	dc, err := ctrl.DirCoverage(t.Context(), daemon.DirCoverageParams{Path: repoPath})
	require.NoError(t, err)
	assert.Equal(t, daemon.RepoStateFailed, dc.RepoState)
	assert.True(t, dc.RetryStopped, "DirCoverage must carry RetryStopped")
}

// Untracking a failed or missing repository removes it from configuration, so
// hasUnavailableRepoLoads stops counting its stale load record and the retry
// loop exits cleanly.
func TestFailedRepoRetryStopsAfterUntrackRemovesConfigEntry(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	repoPath := f.repos["repo"]
	require.NoError(t, os.RemoveAll(repoPath))

	runWarmup(t, context.Background(), f)
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadMissing, load.State)
	require.True(t, hasUnavailableRepoLoads(f.state, nil))

	removed, err := f.state.configManager.Global().RemoveRepoAndSaveIfPresent(repoPath)
	require.NoError(t, err)
	require.True(t, removed)
	assert.False(t, hasUnavailableRepoLoads(f.state, nil),
		"an unconfigured root must not keep the retry loop alive")
	_, found := f.mi.RepoLoadFor(repoPath)
	assert.False(t, found, "removing the root from configuration must drop its stale load record")
	_, pending := f.mi.PendingRepoForPath(repoPath)
	assert.False(t, pending, "sessions in an untracked root must no longer see repo_unavailable")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, nil, zap.NewNop(), []time.Duration{time.Millisecond})
	require.NoError(t, ctx.Err())
}

// A configured path that is missing at startup ends missing, and once the
// directory exists again the background retry loop loads it to ready.
func TestFailedRepoRetryRecoversMissingPathOnceRecreated(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	repoPath := f.repos["repo"]
	backupPath := repoPath + ".bak"
	require.NoError(t, os.Rename(repoPath, backupPath))

	runWarmup(t, context.Background(), f)
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadMissing, load.State)

	// Recreate the repository at its configured path and let the retry loop run.
	require.NoError(t, os.Rename(backupPath, repoPath))
	ctrl := &realController{
		graph:         f.g,
		multiIndexer:  f.mi,
		configManager: f.state.configManager,
		logger:        zap.NewNop(),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})
	require.NoError(t, ctx.Err())

	load, ok = f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadReady, load.State, "reason: %s", load.Reason)
	assert.NotNil(t, f.mi.GetMetadata("repo"))
}

// Recovering a failed repository in the background resolves its references
// under its own topology lane without holding global batch mutation admission,
// so edits in an unrelated repository proceed and read back cleanly.
func TestFailedRepoRetryRecoversAlongsideUnrelatedRepoEdits(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "healthy", "failing")
	failingPath := f.repos["failing"]
	healthyPath := f.repos["healthy"]

	var mu sync.Mutex
	failingCalls := 0
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		if entry.Path == failingPath {
			mu.Lock()
			failingCalls++
			n := failingCalls
			mu.Unlock()
			if n <= 2 {
				return "reconcile", walRefusal(entry)
			}
		}
		return real(ctx)
	})

	runWarmup(t, context.Background(), f)
	load, ok := f.mi.RepoLoadFor(failingPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadFailed, load.State)
	require.NotNil(t, f.mi.GetMetadata("healthy"))

	// Edit the unrelated healthy repository concurrently with failing's recovery.
	editErrCh := make(chan error, 1)
	go func() {
		src := "package a\nfunc A() {}\nfunc EditedDuringRecovery() {}\n"
		if err := os.WriteFile(filepath.Join(healthyPath, "main.go"), []byte(src), 0o644); err != nil {
			editErrCh <- err
			return
		}
		_, err := f.mi.IncrementalReindexRepo("healthy", []string{"main.go"})
		editErrCh <- err
	}()

	ctrl := &realController{
		graph:         f.g,
		multiIndexer:  f.mi,
		configManager: f.state.configManager,
		logger:        zap.NewNop(),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})
	require.NoError(t, ctx.Err())
	require.NoError(t, <-editErrCh)

	load, ok = f.mi.RepoLoadFor(failingPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadReady, load.State, "reason: %s", load.Reason)
	assert.NotNil(t, f.mi.GetMetadata("failing"))
	assert.NotNil(t, f.g.GetNode("healthy/main.go::EditedDuringRecovery"),
		"edit in unrelated repository must commit and read back accurately")
	assert.NotNil(t, f.g.GetNode("failing/main.go::A"),
		"recovered repository must be indexed and queryable")
}
