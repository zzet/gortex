package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/search"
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

// A transient failure that never clears stops after maxTransientRepoRetries
// attempts instead of retrying for the rest of the process, and guidance stops
// promising another background retry. One that clears resets the count, so a
// later run of failures gets the full budget again.
func TestFailedRepoRetryBoundsTransientFailures(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	var mu sync.Mutex
	calls := 0
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		mu.Lock()
		calls = call
		mu.Unlock()
		return "reconcile", walRefusal(entry)
	})

	runWarmup(t, context.Background(), f)
	repoPath := f.repos["repo"]

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, nil, zap.NewNop(), []time.Duration{time.Millisecond})
	require.NoError(t, ctx.Err(), "the loop must exit after bounding transient failures")

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	assert.Equal(t, 2+maxTransientRepoRetries, gotCalls, "two warmup attempts plus the bounded background retries")
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadFailed, load.State)
	assert.True(t, load.RetryStopped)
	assert.NotContains(t, gortexmcp.RepoUnavailableSuggestion(load), "will retry")
}

// A transient failure that recovers resets its attempt count, so the next run
// of failures gets the full budget rather than the attempts already spent.
func TestFailedRepoRetryResetsTransientCountAfterRecovery(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	var mu sync.Mutex
	calls := 0
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		mu.Lock()
		calls = call
		n := calls
		mu.Unlock()
		// The fourth background attempt (call 6: two warmup, then three failed
		// retries, then recovery on the fourth) succeeds; every later attempt
		// fails again.
		if n == 6 {
			return real(ctx)
		}
		return "reconcile", walRefusal(entry)
	})

	runWarmup(t, context.Background(), f)
	repoPath := f.repos["repo"]
	entry := config.RepoEntry{Path: repoPath, Name: "repo"}

	// Simulate the repository failing again right after a real recovery while
	// the same retryUnavailableReposLoop invocation is still running, so the
	// reset of the in-loop failure counter is actually exercised.
	prevHook := afterRecoveredRepoFinishHook
	var reFailed bool
	afterRecoveredRepoFinishHook = func(ctx context.Context, rec indexer.RepoLoad) {
		if rec.Prefix != "repo" || reFailed {
			return
		}
		reFailed = true
		_, _, err := f.mi.UntrackRepoChecked(ctx, rec.Prefix)
		require.NoError(t, err)
		f.mi.ExpectRepos([]config.RepoEntry{entry})
		f.mi.StartRepoLoad(repoPath)
		f.mi.FinishRepoLoad(repoPath, walRefusal(entry))
	}
	t.Cleanup(func() { afterRecoveredRepoFinishHook = prevHook })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, nil, zap.NewNop(), []time.Duration{time.Millisecond})
	require.NoError(t, ctx.Err(), "the loop must exit after the second run of failures is bounded")
	require.True(t, reFailed, "post-recovery failure must have been induced after a real recovery")

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	assert.Equal(t, 6+maxTransientRepoRetries, gotCalls, "recovery resets the count, so the next run gets the full budget")
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadFailed, load.State)
	assert.True(t, load.RetryStopped)
}

// Alternating transient (WAL refusal) and non-transient load errors on a
// continuously unavailable repository must still stop retrying and mark retries
// stopped instead of clearing each other's counter forever.
func TestFailedRepoRetryBoundsAlternatingFailures(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "repo")
	var mu sync.Mutex
	calls := 0
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		mu.Lock()
		calls = call
		n := calls
		mu.Unlock()
		if n%2 == 1 {
			return "reconcile", walRefusal(entry)
		}
		return "track", errors.New("temporary load error")
	})

	runWarmup(t, context.Background(), f)
	repoPath := f.repos["repo"]
	load, ok := f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadFailed, load.State)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, nil, zap.NewNop(), []time.Duration{time.Millisecond})
	require.NoError(t, ctx.Err(), "the loop must exit even when failure causes alternate")

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	assert.Greater(t, gotCalls, 2)
	assert.LessOrEqual(t, gotCalls, 2+maxTransientRepoRetries, "alternating failures must remain bounded")
	load, ok = f.mi.RepoLoadFor(repoPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadFailed, load.State)
	assert.True(t, load.RetryStopped)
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
// and runs edge publication under the reachability topology writer so readers
// see either the old or the new edges, never a half-published mix.
func TestFailedRepoRetryRecoversAlongsideUnrelatedRepoEdits(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "healthy", "consumer", "failing")
	t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

	healthyPath := f.repos["healthy"]
	consumerPath := f.repos["consumer"]
	failingPath := f.repos["failing"]

	// Seed failing (a TypeScript npm package "p") into the store first so it
	// has persisted prior mtimes. On the restarted MultiIndexer below, warmup
	// refuses failing with WAL pressure while healthy (an unrelated Go repo)
	// and consumer (a TypeScript app requiring "p") load cleanly. Because
	// failing is not registered during warmup, consumer/app.ts::consumerCaller
	// stays unresolved. When failing recovers via a warm census_noop reconcile,
	// editing healthy does not touch the npm consumer; ResolveRecoveredRepo is
	// the pass that binds consumer/app.ts::consumerCaller -> failing/index.ts::exported.
	require.NoError(t, os.Remove(filepath.Join(consumerPath, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "package.json"),
		[]byte(`{"name":"app","dependencies":{"p":"^1"}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "app.ts"),
		[]byte("export function consumerCaller() { const { exported } = require('p'); return exported(); }\n"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(failingPath, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(failingPath, "package.json"),
		[]byte(`{"name":"p","exports":"./index.ts"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(failingPath, "index.ts"),
		[]byte("export function exported() { return 42; }\nexport function localCaller() { return exported(); }\n"), 0o644))

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTypeScriptExtractor())
	require.NoError(t, f.mi.Close(context.Background()))
	seedMI := indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
	_, err := seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: failingPath, Name: "failing", Workspace: "shared"})
	require.NoError(t, err)
	require.NoError(t, seedMI.Close(context.Background()))

	entries := []config.RepoEntry{
		{Path: healthyPath, Name: "healthy", Workspace: "isolated"},
		{Path: consumerPath, Name: "consumer", Workspace: "shared"},
		{Path: failingPath, Name: "failing", Workspace: "shared"},
	}
	f.state.configManager.Global().ReplaceRepos(entries)
	f.mi = indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
	t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })
	f.state.multiIndexer = f.mi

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
	require.NotNil(t, f.mi.GetMetadata("consumer"))

	beforePublishEntered := make(chan struct{})
	releaseBeforePublish := make(chan struct{})
	midPublishEntered := make(chan struct{})
	releaseMidPublish := make(chan struct{})
	var releaseBeforeOnce, releaseMidOnce sync.Once
	releaseAll := func() {
		releaseBeforeOnce.Do(func() { close(releaseBeforePublish) })
		releaseMidOnce.Do(func() { close(releaseMidPublish) })
	}
	t.Cleanup(releaseAll)
	t.Cleanup(f.mi.SetResolveRecoveredRepoHookForTest(func(phase, prefix string) {
		if prefix != "failing" {
			return
		}
		switch phase {
		case "before_publish":
			close(beforePublishEntered)
			<-releaseBeforePublish
		case "mid_publish":
			close(midPublishEntered)
			<-releaseMidPublish
		}
	}))

	ctrl := &realController{
		graph:         f.g,
		multiIndexer:  f.mi,
		configManager: f.state.configManager,
		logger:        zap.NewNop(),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})
	}()

	// Phase 1: paused inside ResolveRecoveredRepo on failing's lane before edge
	// publication begins. An edit and read in the unrelated healthy repository
	// must commit and read back without waiting for the resolve, and a
	// reachability read on failing must see the clean pre-publication edges.
	select {
	case <-beforePublishEntered:
	case <-loopDone:
		t.Fatal("retry loop exited before ResolveRecoveredRepo entered before_publish")
	case <-ctx.Done():
		t.Fatalf("timed out waiting for before_publish: %v", ctx.Err())
	}

	editSrc := "package a\nfunc A() {}\nfunc EditedDuringRecovery() {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(healthyPath, "main.go"), []byte(editSrc), 0o644))
	editDone := make(chan error, 1)
	go func() {
		_, err := f.mi.IncrementalReindexRepo("healthy", []string{"main.go"})
		editDone <- err
	}()
	select {
	case err := <-editDone:
		require.NoError(t, err, "unrelated repository edit must commit without waiting for ResolveRecoveredRepo")
	case <-time.After(5 * time.Second):
		t.Fatal("unrelated repository edit waited behind ResolveRecoveredRepo")
	}
	require.NotNil(t, f.g.GetNode("healthy/main.go::EditedDuringRecovery"),
		"edit in unrelated repository must read back immediately while ResolveRecoveredRepo is paused")

	// Publish reachability after ReconcileRepoCtx (and healthy's edit) so the
	// cached record for failing/index.ts::exported is hot immediately before
	// ResolveRecoveredRepo's own publication pass begins. That proves
	// ResolveRecoveredRepo itself — not ReconcileRepoCtx — guards publication
	// and invalidates the cached reach record.
	require.True(t, reach.AwaitFrontierReads(ctx))
	reach.BuildIndex(f.g)
	oldD1, _, _, oldHit, _ := reach.LookupCached(f.g, "failing/index.ts::exported")
	require.True(t, oldHit, "cached reach record must be hot before ResolveRecoveredRepo publishes")
	assert.Equal(t, []string{"failing/index.ts::localCaller"}, reachEntryIDs(oldD1),
		"reachability read before publication must see the clean old edges")

	// Phase 2: release into edge publication and pause mid-publication (inside
	// beginRepositoryTopologyMutation, after runCrossRepoResolveFiles and
	// before postPublishGoModules / ReconcileContractEdges). Unrelated
	// admission lanes and direct reads remain unblocked; reachability reads
	// wait until publication completes so they never observe a stale cache or
	// a half-published mix. (An IncrementalReindexRepo on healthy enters its
	// lane immediately but waits at reach.BeginRepoTopologyMutation while the
	// whole-graph topology writer is held, matching TrackRepoCtx.)
	releaseBeforeOnce.Do(func() { close(releaseBeforePublish) })
	select {
	case <-midPublishEntered:
	case <-loopDone:
		t.Fatal("retry loop exited before ResolveRecoveredRepo entered mid_publish")
	case <-ctx.Done():
		t.Fatalf("timed out waiting for mid_publish: %v", ctx.Err())
	}

	require.Equal(t, 1, reach.Topology(f.g).WholeGraph.Writers,
		"ResolveRecoveredRepo must hold the reachability topology writer during edge publication")
	releaseLane, free := f.mi.TryRepositoryMutationLanes([]string{"healthy"})
	require.True(t, free, "unrelated repository lane must remain free at admission mid-publication")
	releaseLane()
	require.NotNil(t, f.g.GetNode("healthy/main.go::EditedDuringRecovery"),
		"direct reads in unrelated repository must not block mid-publication")

	type reachResult struct {
		d1     []reach.Entry
		hit    bool
		status reach.Status
	}
	midLookupCh := make(chan reachResult, 1)
	go func() {
		d1, _, _, hit, status := reach.LookupContext(ctx, f.g, "failing/index.ts::exported")
		midLookupCh <- reachResult{d1: d1, hit: hit, status: status}
	}()
	select {
	case res := <-midLookupCh:
		t.Fatalf("reachability read escaped mid-publication: %+v", res)
	case <-time.After(25 * time.Millisecond):
	}

	// Phase 3: release edge publication and verify the waiting reachability
	// read and final cross-repo edges.
	releaseMidOnce.Do(func() { close(releaseMidPublish) })
	select {
	case <-loopDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for retry loop after release: %v", ctx.Err())
	}
	require.NoError(t, ctx.Err())

	select {
	case res := <-midLookupCh:
		require.True(t, res.hit)
		require.False(t, res.status.Incomplete())
		assert.ElementsMatch(t,
			[]string{"failing/index.ts::localCaller", "consumer/app.ts::consumerCaller"},
			reachEntryIDs(res.d1),
			"reachability read started during publication must observe the complete final edges")
	case <-time.After(5 * time.Second):
		t.Fatal("reachability read stayed blocked after ResolveRecoveredRepo released")
	}

	load, ok = f.mi.RepoLoadFor(failingPath)
	require.True(t, ok)
	assert.Equal(t, indexer.RepoLoadReady, load.State, "reason: %s", load.Reason)
	assert.NotNil(t, f.mi.GetMetadata("failing"))
	assert.NotNil(t, f.g.GetNode("healthy/main.go::EditedDuringRecovery"))
	assert.NotNil(t, f.g.GetNode("failing/index.ts::exported"))

	var boundCrossRepo bool
	for _, e := range f.g.GetOutEdges("consumer/app.ts::consumerCaller") {
		if e.To == "failing/index.ts::exported" && e.Kind == graph.EdgeCalls {
			boundCrossRepo = true
			break
		}
	}
	assert.True(t, boundCrossRepo, "final cross-repo call edge must be bound after ResolveRecoveredRepo completes")
}

func reachEntryIDs(entries []reach.Entry) []string {
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	return ids
}

// Between FinishRepoLoad marking a recovered repository ready and
// ResolveRecoveredRepo publishing its cross-repository edges, public Probe and
// both ordinary and explicit-freshness MCP relationship reads must report
// relationships as pending (never exact or fresh), while a plain current-file
// read in the recovered repository stays unblocked. Once ResolveRecoveredRepo
// finishes, Probe clears RelationsPending and both relationship reads return
// the bound cross-repository edge without a pending marker.
func TestFailedRepoRetryKeepsRelationsPendingUntilResolvePublishes(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "consumer", "failing")
	t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

	consumerPath := f.repos["consumer"]
	failingPath := f.repos["failing"]

	require.NoError(t, os.Remove(filepath.Join(consumerPath, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "package.json"),
		[]byte(`{"name":"app","dependencies":{"p":"^1"}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "app.ts"),
		[]byte("export function consumerCaller() { const { exported } = require('p'); return exported(); }\n"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(failingPath, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(failingPath, "package.json"),
		[]byte(`{"name":"p","exports":"./index.ts"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(failingPath, "index.ts"),
		[]byte("export function exported() { return 42; }\nexport function localCaller() { return exported(); }\n"), 0o644))

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTypeScriptExtractor())
	require.NoError(t, f.mi.Close(context.Background()))
	seedMI := indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
	_, err := seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: failingPath, Name: "failing", Workspace: "shared"})
	require.NoError(t, err)
	require.NoError(t, seedMI.Close(context.Background()))

	entries := []config.RepoEntry{
		{Path: consumerPath, Name: "consumer", Workspace: "shared"},
		{Path: failingPath, Name: "failing", Workspace: "shared"},
	}
	f.state.configManager.Global().ReplaceRepos(entries)
	f.mi = indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
	f.state.multiIndexer = f.mi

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
	// Clear the startup warmup relations guard so the test proves recovery's
	// own guard — not initial warmup — holds relationships pending.
	f.mi.CompleteStartupRelations()
	require.False(t, f.mi.RelationsPending())

	load, ok := f.mi.RepoLoadFor(failingPath)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadFailed, load.State)
	require.NotNil(t, f.mi.GetMetadata("consumer"))

	ctrl := &realController{
		graph:         f.g,
		multiIndexer:  f.mi,
		configManager: f.state.configManager,
		logger:        zap.NewNop(),
	}
	ctrl.ready.Store(true)
	mw, err := indexer.NewMultiWatcher(f.mi, map[string]config.WatchConfig{"consumer": config.Default().Watch}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, ctrl.startAndAttachWatcher(t.Context(), mw))
	t.Cleanup(func() {
		ctrl.StopWatcher()
		_ = mw.Stop()
	})

	srv := gortexmcp.NewServer(query.NewEngine(f.g), f.g, nil, nil, zap.NewNop(), nil, gortexmcp.MultiRepoOptions{
		MultiIndexer: f.mi, ConfigManager: f.state.configManager,
	})
	srv.SetWatcher(mw)
	disp := newMCPDispatcher(srv, f.mi, zap.NewNop())
	failingSess := &daemon.Session{ID: "recovery-relations-failing", CWD: failingPath}
	consumerSess := &daemon.Session{ID: "recovery-relations-consumer", CWD: consumerPath}

	probeBefore, err := ctrl.Probe(t.Context())
	require.NoError(t, err)
	require.False(t, probeBefore.RelationsPending, "startup relations guard must be clear before recovery starts")

	// Pause right after FinishRepoLoad marks failing ready, before watcher
	// attach and before ResolveRecoveredRepo publishes cross-repo edges.
	afterFinishEntered := make(chan struct{})
	releaseAfterFinish := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseAfterFinish) }) }
	t.Cleanup(release)

	prevHook := afterRecoveredRepoFinishHook
	afterRecoveredRepoFinishHook = func(ctx context.Context, rec indexer.RepoLoad) {
		if rec.Prefix != "failing" {
			return
		}
		close(afterFinishEntered)
		select {
		case <-releaseAfterFinish:
		case <-ctx.Done():
		}
	}
	t.Cleanup(func() { afterRecoveredRepoFinishHook = prevHook })

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})
	}()

	select {
	case <-afterFinishEntered:
	case <-loopDone:
		t.Fatal("retry loop exited before afterRecoveredRepoFinishHook fired")
	case <-ctx.Done():
		t.Fatalf("timed out waiting for afterRecoveredRepoFinishHook: %v", ctx.Err())
	}

	parseToolJSON := func(parsed map[string]any) (payload map[string]any, isErr bool, rawText string) {
		t.Helper()
		result, ok := parsed["result"].(map[string]any)
		require.True(t, ok, "reply missing result: %v", parsed)
		isErr, _ = result["isError"].(bool)
		if content, ok := result["content"].([]any); ok && len(content) > 0 {
			if first, ok := content[0].(map[string]any); ok {
				rawText, _ = first["text"].(string)
			}
		}
		if !isErr && rawText != "" {
			_ = json.Unmarshal([]byte(rawText), &payload)
		}
		return payload, isErr, rawText
	}
	callTool := func(id int, sess *daemon.Session, tool string, args map[string]any) (map[string]any, bool, string) {
		t.Helper()
		frame, frameErr := buildToolCallFrame(id, tool, args)
		require.NoError(t, frameErr)
		reply := dispatchJSON(t, disp, sess, string(frame))
		return parseToolJSON(reply)
	}

	// 1. Public Probe reports failing as ready AND RelationsPending=true.
	probeMid, err := ctrl.Probe(t.Context())
	require.NoError(t, err)
	assert.True(t, probeMid.RelationsPending, "Probe must report relations pending between FinishRepoLoad and ResolveRecoveredRepo")
	var failingProbeState string
	for _, r := range probeMid.TrackedRepos {
		if r.Prefix == "failing" {
			failingProbeState = r.State
		}
	}
	assert.Equal(t, daemon.RepoStateReady, failingProbeState)

	// 2. Control: plain current-file read in the recovered repo is NOT blocked
	// and is NOT marked pending.
	_, fileIsErr, fileText := callTool(10, failingSess, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": filepath.Join(failingPath, "index.ts")},
	})
	assert.False(t, fileIsErr, "current-file read must not be blocked: %s", fileText)
	assert.Contains(t, fileText, "export function exported()")
	assert.NotContains(t, fileText, "relations: pending")

	// 3. Ordinary MCP cross-repo relationship reads (relations.callers from
	// both working directories) report typed pending, never exact.
	for i, tc := range []struct {
		name string
		sess *daemon.Session
	}{
		{"provider_cwd", failingSess},
		{"consumer_cwd", consumerSess},
	} {
		callersMid, callersMidErr, callersMidText := callTool(11+i, tc.sess, "relations", map[string]any{
			"operation": "callers",
			"target":    map[string]any{"symbol": "failing/index.ts::exported"},
			"output":    map[string]any{"format": "json"},
		})
		require.False(t, callersMidErr, "%s: ordinary relations.callers should return labelled pending reply: %s", tc.name, callersMidText)
		midFreshness, ok := callersMid["freshness"].(map[string]any)
		require.True(t, ok, "%s: ordinary relations.callers must carry freshness rider while recovery relations are pending: %s", tc.name, callersMidText)
		assert.Equal(t, "pending", midFreshness["graph_freshness"], tc.name)
		assert.Equal(t, "relations", midFreshness["freshness_scope"], tc.name)
		assert.Equal(t, false, midFreshness["complete"], tc.name)
	}

	// 4. Explicit-freshness MCP cross-repo relationship reads (require_fresh)
	// from both working directories must report pending and never certify fresh.
	for i, tc := range []struct {
		name string
		sess *daemon.Session
	}{
		{"provider_cwd", failingSess},
		{"consumer_cwd", consumerSess},
	} {
		_, reqFreshErr, reqFreshText := callTool(13+i, tc.sess, "relations", map[string]any{
			"operation":       "callers",
			"target":          map[string]any{"symbol": "failing/index.ts::exported"},
			"output":          map[string]any{"format": "json"},
			"require_fresh":   true,
			"freshness_scope": "relations",
			"wait_deadline":   time.Now().Add(60 * time.Millisecond).Format(time.RFC3339Nano),
		})
		assert.True(t, reqFreshErr, "%s: require_fresh relations.callers must not certify fresh while recovery relations are pending: %s", tc.name, reqFreshText)
		assert.Contains(t, reqFreshText, "pending", tc.name)
		assert.NotContains(t, reqFreshText, `"graph_freshness":"fresh"`, tc.name)
	}

	// Release the hook so watcher attach and ResolveRecoveredRepo complete.
	release()
	select {
	case <-loopDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for retry loop after release: %v", ctx.Err())
	}
	require.NoError(t, ctx.Err())

	// After publication: Probe clears RelationsPending and both ordinary and
	// explicit-freshness relationship reads return the exact bound callers.
	probeAfter, err := ctrl.Probe(t.Context())
	require.NoError(t, err)
	assert.False(t, probeAfter.RelationsPending, "Probe must clear RelationsPending after ResolveRecoveredRepo completes")

	for i, tc := range []struct {
		name string
		sess *daemon.Session
	}{
		{"provider_cwd", failingSess},
		{"consumer_cwd", consumerSess},
	} {
		callersAfter, callersAfterErr, callersAfterText := callTool(21+i, tc.sess, "relations", map[string]any{
			"operation": "callers",
			"target":    map[string]any{"symbol": "failing/index.ts::exported"},
			"output":    map[string]any{"format": "json"},
		})
		require.False(t, callersAfterErr, "%s: ordinary relations.callers after publication failed: %s", tc.name, callersAfterText)
		assert.Nil(t, callersAfter["freshness"], "%s: ordinary relations.callers after publication must be exact without pending freshness: %s", tc.name, callersAfterText)
		assert.Contains(t, callersAfterText, "consumer/app.ts::consumerCaller", tc.name)
		assert.Contains(t, callersAfterText, "failing/index.ts::localCaller", tc.name)
	}

	callersFreshAfter, callersFreshAfterErr, callersFreshAfterText := callTool(23, failingSess, "relations", map[string]any{
		"operation":       "callers",
		"target":          map[string]any{"symbol": "failing/index.ts::exported"},
		"output":          map[string]any{"format": "json"},
		"require_fresh":   true,
		"freshness_scope": "relations",
	})
	require.False(t, callersFreshAfterErr, "require_fresh relations.callers after publication must succeed: %s", callersFreshAfterText)
	assert.Contains(t, callersFreshAfterText, "consumer/app.ts::consumerCaller")
	assert.Contains(t, callersFreshAfterText, "failing/index.ts::localCaller")
	if fAfter, ok := callersFreshAfter["freshness"].(map[string]any); ok {
		assert.NotEqual(t, "pending", fAfter["graph_freshness"], "require_fresh after publication must not report pending: %s", callersFreshAfterText)
	}
}

type refusingReindexStore struct {
	*store_sqlite.Store
	refuse     atomic.Bool
	refuseFile atomic.Value // optional string: refuse only batches touching this file
	calls      atomic.Int32
}

func (s *refusingReindexStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.ReindexEdgesApplied(batch)
}

func (s *refusingReindexStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.ReindexEdgesTryApplied(batch, 0)
}

func (s *refusingReindexStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	if s.refuse.Load() && len(batch) > 0 {
		target, _ := s.refuseFile.Load().(string)
		if target == "" {
			s.calls.Add(1)
			return false
		}
		for _, ri := range batch {
			if ri.Edge != nil && ri.Edge.FilePath == target {
				s.calls.Add(1)
				return false
			}
		}
	}
	return s.Store.ReindexEdgesTryApplied(batch, maxWait)
}

// When post-recovery catch-up fails or a write is refused — either during
// cross-repository resolution or during the Go module follow-up — nothing may
// clear RelationsPending.
func TestFailedRepoRetryKeepsRelationsPendingOnCatchupFailure(t *testing.T) {
	runCase := func(t *testing.T, goModules bool) {
		t.Helper()
		f := newWarmupWALRetryFixture(t, "consumer", "failing")
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		consumerPath := f.repos["consumer"]
		failingPath := f.repos["failing"]
		var targetSymbol string
		if goModules {
			require.NoError(t, os.WriteFile(filepath.Join(failingPath, "go.mod"),
				[]byte("module example.org/failing\n\ngo 1.24\n"), 0o644))
			// Seed failing without Exported so warmup leaves consumer's
			// call to failing.Exported() unbound until recovery reloads failing.
			require.NoError(t, os.WriteFile(filepath.Join(failingPath, "main.go"),
				[]byte("package failing\n\nfunc Before() {}\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "go.mod"),
				[]byte("module example.org/consumer\n\ngo 1.24\n\nrequire example.org/failing v0.0.0\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "main.go"),
				[]byte("package consumer\n\nimport \"example.org/failing\"\n\nfunc ConsumerCaller() int { return failing.Exported() }\n"), 0o644))
			targetSymbol = "failing/main.go::Exported"
		} else {
			require.NoError(t, os.Remove(filepath.Join(consumerPath, "main.go")))
			require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "package.json"),
				[]byte(`{"name":"app","dependencies":{"p":"^1"}}`), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "app.ts"),
				[]byte("export function consumerCaller() { const { exported } = require('p'); return exported(); }\n"), 0o644))
			require.NoError(t, os.Remove(filepath.Join(failingPath, "main.go")))
			require.NoError(t, os.WriteFile(filepath.Join(failingPath, "package.json"),
				[]byte(`{"name":"p","exports":"./index.ts"}`), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(failingPath, "index.ts"),
				[]byte("export function exported() { return 42; }\n"), 0o644))
			targetSymbol = "failing/index.ts::exported"
		}

		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		reg.Register(languages.NewTypeScriptExtractor())
		require.NoError(t, f.mi.Close(context.Background()))

		refusing := &refusingReindexStore{Store: f.g}
		seedMI := indexer.NewMultiIndexer(refusing, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		_, err := seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: failingPath, Name: "failing", Workspace: "shared"})
		require.NoError(t, err)
		require.NoError(t, seedMI.Close(context.Background()))

		entries := []config.RepoEntry{
			{Path: consumerPath, Name: "consumer", Workspace: "shared"},
			{Path: failingPath, Name: "failing", Workspace: "shared"},
		}
		f.state.configManager.Global().ReplaceRepos(entries)
		f.mi = indexer.NewMultiIndexer(refusing, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
		f.state.multiIndexer = f.mi
		f.state.graph = refusing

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
		f.mi.CompleteStartupRelations()
		require.False(t, f.mi.RelationsPending())

		// Refuse consumer rebind writes during recovery/catch-up. Wait until
		// the loop has attempted catch-up #1 (refused) and entered catch-up #2,
		// then verify Probe and MCP relations stay pending even after ctx
		// cancellation stops the loop.
		secondCatchup := make(chan struct{})
		var secondOnce sync.Once
		var catchups atomic.Int32
		if goModules {
			// Now add Exported to failing/main.go (with a newer mtime) so
			// recovery reparses it and triggers the Go module follow-up into
			// consumer/main.go.
			failingMain := filepath.Join(failingPath, "main.go")
			require.NoError(t, os.WriteFile(failingMain,
				[]byte("package failing\n\nfunc Exported() int { return 42 }\n"), 0o644))
			future := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(failingMain, future, future))
			refusing.refuseFile.Store("consumer/main.go")
			refusing.refuse.Store(true)
		}
		restoreHook := f.mi.SetResolveRecoveredRepoHookForTest(func(phase, prefix string) {
			if phase == "before_publish" && prefix == "failing" {
				if !goModules {
					refusing.refuse.Store(true)
				}
				if catchups.Add(1) == 2 {
					secondOnce.Do(func() { close(secondCatchup) })
				}
			}
		})
		t.Cleanup(restoreHook)

		ctrl := &realController{
			graph:         refusing,
			multiIndexer:  f.mi,
			configManager: f.state.configManager,
			logger:        zap.NewNop(),
		}
		ctrl.ready.Store(true)

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})
		}()

		select {
		case <-secondCatchup:
		case <-loopDone:
			t.Fatal("retry loop exited while catch-up write was still refused")
		case <-ctx.Done():
			t.Fatalf("timed out waiting for second catch-up attempt: %v", ctx.Err())
		}

		require.GreaterOrEqual(t, refusing.calls.Load(), int32(1), "ResolveRecoveredRepo must have attempted and been refused a reindex write")
		assert.True(t, f.mi.RelationsPending(), "refused catch-up must keep RelationsPending set")

		probe, err := ctrl.Probe(t.Context())
		require.NoError(t, err)
		assert.True(t, probe.RelationsPending, "Probe must keep RelationsPending=true when catch-up write is refused")

		srv := gortexmcp.NewServer(query.NewEngine(refusing), refusing, nil, nil, zap.NewNop(), nil, gortexmcp.MultiRepoOptions{
			MultiIndexer: f.mi, ConfigManager: f.state.configManager,
		})
		disp := newMCPDispatcher(srv, f.mi, zap.NewNop())
		frame, err := buildToolCallFrame(31, "relations", map[string]any{
			"operation": "callers",
			"target":    map[string]any{"symbol": targetSymbol},
			"output":    map[string]any{"format": "json"},
		})
		require.NoError(t, err)
		reply := dispatchJSON(t, disp, &daemon.Session{ID: "refused-catchup", CWD: failingPath}, string(frame))
		result, ok := reply["result"].(map[string]any)
		require.True(t, ok, "reply: %v", reply)
		content, ok := result["content"].([]any)
		require.True(t, ok && len(content) > 0, "reply: %v", reply)
		text, _ := content[0].(map[string]any)["text"].(string)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(text), &payload), "text: %s", text)
		freshness, ok := payload["freshness"].(map[string]any)
		require.True(t, ok, "relations.callers must stay pending after refused catch-up: %s", text)
		assert.Equal(t, "pending", freshness["graph_freshness"])
		assert.Equal(t, "relations", freshness["freshness_scope"])

		// Canceling the loop while catch-up is still refused must not clear pending.
		cancel()
		select {
		case <-loopDone:
		case <-time.After(5 * time.Second):
			t.Fatal("retry loop did not exit after cancel")
		}
		assert.True(t, f.mi.RelationsPending(), "canceling retry loop with refused catch-up must not clear RelationsPending")
	}

	t.Run("cross-repo write refusal", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("go module follow-up write refusal", func(t *testing.T) {
		runCase(t, true)
	})
}

// A transient write refusal during post-recovery catch-up must retry ONLY
// ResolveRecoveredRepo on the next backoff tick (no reload, no second watcher
// attach), keeping Probe and MCP relation reads pending until catch-up #2
// publishes cleanly, and clearing exactly once on success or repo removal.
func TestFailedRepoRetryRetriesFailedCatchupWithoutReloading(t *testing.T) {
	setupFixture := func(t *testing.T) (
		f *warmupWALRetryFixture,
		refusing *refusingReindexStore,
		ctrl *realController,
		disp *mcpDispatcher,
		failingPath string,
		consumerPath string,
		recoveryLoads *atomic.Int32,
		watcherAttaches *atomic.Int32,
	) {
		t.Helper()
		f = newWarmupWALRetryFixture(t, "consumer", "failing")
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		consumerPath = f.repos["consumer"]
		failingPath = f.repos["failing"]
		require.NoError(t, os.Remove(filepath.Join(consumerPath, "main.go")))
		require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "package.json"),
			[]byte(`{"name":"app","dependencies":{"p":"^1"}}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "app.ts"),
			[]byte("export function consumerCaller() { const { exported } = require('p'); return exported(); }\n"), 0o644))
		require.NoError(t, os.Remove(filepath.Join(failingPath, "main.go")))
		require.NoError(t, os.WriteFile(filepath.Join(failingPath, "package.json"),
			[]byte(`{"name":"p","exports":"./index.ts"}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(failingPath, "index.ts"),
			[]byte("export function exported() { return 42; }\nexport function localCaller() { return exported(); }\n"), 0o644))

		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		reg.Register(languages.NewTypeScriptExtractor())
		require.NoError(t, f.mi.Close(context.Background()))

		refusing = &refusingReindexStore{Store: f.g}
		seedMI := indexer.NewMultiIndexer(refusing, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		_, err := seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: failingPath, Name: "failing", Workspace: "shared"})
		require.NoError(t, err)
		require.NoError(t, seedMI.Close(context.Background()))

		entries := []config.RepoEntry{
			{Path: consumerPath, Name: "consumer", Workspace: "shared"},
			{Path: failingPath, Name: "failing", Workspace: "shared"},
		}
		f.state.configManager.Global().ReplaceRepos(entries)
		f.mi = indexer.NewMultiIndexer(refusing, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
		f.state.multiIndexer = f.mi
		f.state.graph = refusing

		recoveryLoads = &atomic.Int32{}
		watcherAttaches = &atomic.Int32{}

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
				recoveryLoads.Add(1)
			}
			return real(ctx)
		})

		runWarmup(t, context.Background(), f)
		f.mi.CompleteStartupRelations()
		require.False(t, f.mi.RelationsPending())

		ctrl = &realController{
			graph:         refusing,
			multiIndexer:  f.mi,
			configManager: f.state.configManager,
			logger:        zap.NewNop(),
		}
		ctrl.ready.Store(true)
		mw, err := indexer.NewMultiWatcher(f.mi, map[string]config.WatchConfig{"consumer": config.Default().Watch}, zap.NewNop())
		require.NoError(t, err)
		require.NoError(t, ctrl.startAndAttachWatcher(t.Context(), mw))
		t.Cleanup(func() {
			ctrl.StopWatcher()
			_ = mw.Stop()
		})

		prevAttachHook := afterRecoveredRepoWatcherAttachHook
		afterRecoveredRepoWatcherAttachHook = func(prefix string) {
			if prefix == "failing" {
				watcherAttaches.Add(1)
			}
		}
		t.Cleanup(func() { afterRecoveredRepoWatcherAttachHook = prevAttachHook })

		srv := gortexmcp.NewServer(query.NewEngine(refusing), refusing, nil, nil, zap.NewNop(), nil, gortexmcp.MultiRepoOptions{
			MultiIndexer: f.mi, ConfigManager: f.state.configManager,
		})
		srv.SetWatcher(mw)
		disp = newMCPDispatcher(srv, f.mi, zap.NewNop())
		return f, refusing, ctrl, disp, failingPath, consumerPath, recoveryLoads, watcherAttaches
	}

	t.Run("transient refusal then success", func(t *testing.T) {
		f, refusing, ctrl, disp, failingPath, consumerPath, recoveryLoads, watcherAttaches := setupFixture(t)

		var catchups atomic.Int32
		secondEntered := make(chan struct{})
		releaseSecond := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
		t.Cleanup(release)

		restoreHook := f.mi.SetResolveRecoveredRepoHookForTest(func(phase, prefix string) {
			if phase != "before_publish" || prefix != "failing" {
				return
			}
			switch catchups.Add(1) {
			case 1:
				// Refuse catch-up #1 deterministically.
				refusing.refuse.Store(true)
			case 2:
				// Pause right before catch-up #2 so the test can sample Probe
				// and MCP reads between the refused first catch-up and the
				// succeeding second catch-up.
				close(secondEntered)
				<-releaseSecond
				refusing.refuse.Store(false)
			}
		})
		t.Cleanup(restoreHook)

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})
		}()

		select {
		case <-secondEntered:
		case <-loopDone:
			t.Fatal("retry loop exited before second catch-up ran")
		case <-ctx.Done():
			t.Fatalf("timed out waiting for second catch-up: %v", ctx.Err())
		}

		// Between catch-up #1 (refused) and catch-up #2 (paused): relations
		// stay pending on Probe and MCP, and neither load nor watcher attach
		// ran a second time.
		assert.Equal(t, int32(1), recoveryLoads.Load(), "recovered repo must not reload on catch-up retry")
		assert.Equal(t, int32(1), watcherAttaches.Load(), "recovered repo watcher must not reattach on catch-up retry")
		assert.Equal(t, int32(2), catchups.Load())
		assert.GreaterOrEqual(t, refusing.calls.Load(), int32(1))

		probeMid, err := ctrl.Probe(t.Context())
		require.NoError(t, err)
		assert.True(t, probeMid.RelationsPending, "Probe must stay pending before second catch-up succeeds")

		callCallers := func(id int, cwd string) (map[string]any, string) {
			t.Helper()
			frame, frameErr := buildToolCallFrame(id, "relations", map[string]any{
				"operation": "callers",
				"target":    map[string]any{"symbol": "failing/index.ts::exported"},
				"output":    map[string]any{"format": "json"},
			})
			require.NoError(t, frameErr)
			reply := dispatchJSON(t, disp, &daemon.Session{ID: "catchup-retry", CWD: cwd}, string(frame))
			result, ok := reply["result"].(map[string]any)
			require.True(t, ok, "reply: %v", reply)
			content, ok := result["content"].([]any)
			require.True(t, ok && len(content) > 0, "reply: %v", reply)
			text, _ := content[0].(map[string]any)["text"].(string)
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(text), &payload), "text: %s", text)
			return payload, text
		}

		midPayload, midText := callCallers(41, failingPath)
		midFreshness, ok := midPayload["freshness"].(map[string]any)
		require.True(t, ok, "MCP relations.callers must report pending before second catch-up: %s", midText)
		assert.Equal(t, "pending", midFreshness["graph_freshness"])
		assert.Equal(t, "relations", midFreshness["freshness_scope"])

		// Release catch-up #2 (with refusal cleared) and verify loop exits
		// cleanly after exactly 1 load, 1 watcher attach, and 2 catch-ups.
		release()
		select {
		case <-loopDone:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for retry loop after second catch-up: %v", ctx.Err())
		}

		assert.Equal(t, int32(1), recoveryLoads.Load(), "must reload exactly once")
		assert.Equal(t, int32(1), watcherAttaches.Load(), "must attach watcher exactly once")
		assert.Equal(t, int32(2), catchups.Load(), "must run exactly two catch-ups")
		assert.False(t, f.mi.RelationsPending())

		probeAfter, err := ctrl.Probe(t.Context())
		require.NoError(t, err)
		assert.False(t, probeAfter.RelationsPending, "Probe must clear RelationsPending after second catch-up succeeds")

		for i, cwd := range []string{failingPath, consumerPath} {
			afterPayload, afterText := callCallers(42+i, cwd)
			assert.Nil(t, afterPayload["freshness"], "MCP relations.callers must clear pending after second catch-up: %s", afterText)
			assert.Contains(t, afterText, "consumer/app.ts::consumerCaller")
			assert.Contains(t, afterText, "failing/index.ts::localCaller")
		}
	})

	t.Run("removed repo clears pending once", func(t *testing.T) {
		f, refusing, ctrl, _, failingPath, consumerPath, recoveryLoads, watcherAttaches := setupFixture(t)

		firstRefused := make(chan struct{})
		var firstOnce sync.Once
		restoreHook := f.mi.SetResolveRecoveredRepoHookForTest(func(phase, prefix string) {
			if phase == "before_publish" && prefix == "failing" {
				refusing.refuse.Store(true)
			}
			if phase == "mid_publish" && prefix == "failing" {
				firstOnce.Do(func() { close(firstRefused) })
			}
		})
		t.Cleanup(restoreHook)

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{15 * time.Millisecond})
		}()

		select {
		case <-firstRefused:
		case <-loopDone:
			t.Fatal("retry loop exited before first catch-up refusal")
		case <-ctx.Done():
			t.Fatalf("timed out waiting for first catch-up: %v", ctx.Err())
		}

		// Remove the recovered repository from config and MultiIndexer while
		// its catch-up debt is pending; the next tick must clear pending once
		// and exit cleanly.
		f.state.configManager.Global().ReplaceRepos([]config.RepoEntry{
			{Path: consumerPath, Name: "consumer", Workspace: "shared"},
		})
		f.mi.UntrackRepo("failing")
		_ = failingPath

		select {
		case <-loopDone:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for retry loop to clear debt for removed repo: %v", ctx.Err())
		}
		assert.Equal(t, int32(1), recoveryLoads.Load())
		assert.Equal(t, int32(1), watcherAttaches.Load())
		assert.False(t, f.mi.RelationsPending(), "removing a recovered repo must clear its pending recovery relations")
	})
}

// An unrelated Go-module refusal queued in GoModuleDepRetry must not prevent a
// recovered repository whose own catch-up succeeds from clearing
// RelationsPending on Probe and MCP reads.
func TestFailedRepoRetryClearsPendingDespiteUnrelatedGoModuleDebt(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "otherconsumer", "otherprovider", "consumer", "failing")
	t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

	otherConsumerPath := f.repos["otherconsumer"]
	otherProviderPath := f.repos["otherprovider"]
	consumerPath := f.repos["consumer"]
	failingPath := f.repos["failing"]

	require.NoError(t, os.WriteFile(filepath.Join(otherProviderPath, "go.mod"),
		[]byte("module example.org/otherprovider\n\ngo 1.24\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(otherProviderPath, "main.go"),
		[]byte("package otherprovider\n\nfunc Other() int { return 7 }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(otherConsumerPath, "go.mod"),
		[]byte("module example.org/otherconsumer\n\ngo 1.24\n\nrequire example.org/otherprovider v0.0.0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(otherConsumerPath, "main.go"),
		[]byte("package otherconsumer\n\nimport \"example.org/otherprovider\"\n\nfunc OtherCaller() int { return otherprovider.Other() }\n"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(failingPath, "go.mod"),
		[]byte("module example.org/failing\n\ngo 1.24\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(failingPath, "main.go"),
		[]byte("package failing\n\nfunc Before() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "go.mod"),
		[]byte("module example.org/consumer\n\ngo 1.24\n\nrequire example.org/failing v0.0.0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "main.go"),
		[]byte("package consumer\n\nimport \"example.org/failing\"\n\nfunc ConsumerCaller() int { return failing.Exported() }\n"), 0o644))

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	require.NoError(t, f.mi.Close(context.Background()))

	refusing := &refusingReindexStore{Store: f.g}
	seedMI := indexer.NewMultiIndexer(refusing, reg, search.NewNull(), f.state.configManager, zap.NewNop())
	_, err := seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: failingPath, Name: "failing", Workspace: "shared"})
	require.NoError(t, err)
	require.NoError(t, seedMI.Close(context.Background()))

	entries := []config.RepoEntry{
		{Path: otherConsumerPath, Name: "otherconsumer", Workspace: "shared"},
		{Path: otherProviderPath, Name: "otherprovider", Workspace: "shared"},
		{Path: consumerPath, Name: "consumer", Workspace: "shared"},
		{Path: failingPath, Name: "failing", Workspace: "shared"},
	}
	f.state.configManager.Global().ReplaceRepos(entries)
	f.mi = indexer.NewMultiIndexer(refusing, reg, search.NewNull(), f.state.configManager, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
	f.state.multiIndexer = f.mi
	f.state.graph = refusing

	// Refuse ONLY otherconsumer/main.go throughout warmup and recovery so an
	// unrelated Go-module refusal is queued and remains owed.
	refusing.refuseFile.Store("otherconsumer/main.go")
	refusing.refuse.Store(true)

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
	f.mi.CompleteStartupRelations()
	require.False(t, f.mi.RelationsPending())

	// Ensure unrelated Go-module refusal was actually queued during warmup /
	// post-publish tracking of otherprovider.
	require.GreaterOrEqual(t, refusing.calls.Load(), int32(1), "unrelated otherconsumer batch must have been refused")

	// Add Exported to failing/main.go so recovery binds consumer -> failing.
	failingMain := filepath.Join(failingPath, "main.go")
	require.NoError(t, os.WriteFile(failingMain,
		[]byte("package failing\n\nfunc Exported() int { return 42 }\n"), 0o644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(failingMain, future, future))

	ctrl := &realController{
		graph:         refusing,
		multiIndexer:  f.mi,
		configManager: f.state.configManager,
		logger:        zap.NewNop(),
	}
	ctrl.ready.Store(true)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})

	assert.False(t, f.mi.RelationsPending(), "unrelated Go-module debt must not keep recovered repo relations pending")
	probe, err := ctrl.Probe(t.Context())
	require.NoError(t, err)
	assert.False(t, probe.RelationsPending, "Probe must clear RelationsPending despite unrelated Go-module debt")

	var bound bool
	for _, e := range refusing.GetOutEdges("consumer/main.go::ConsumerCaller") {
		if e.To == "failing/main.go::Exported" && e.Kind == graph.EdgeCalls {
			bound = true
			break
		}
	}
	assert.True(t, bound, "recovered repo's own consumer edge must be bound")
}

// Once a recovered repository's catch-up fails non-transiently enough times to
// stop retrying and retryUnavailableReposLoop exits, relations must remain
// pending — and then clear immediately when that repository is later untracked
// or replaced, with no new recovery and no reattempt of the stopped write.
func TestFailedRepoRetryStoppedCatchupClearsOnUntrackOrReplacement(t *testing.T) {
	runCase := func(t *testing.T, action string) {
		t.Helper()
		f := newWarmupWALRetryFixture(t, "consumer", "failing")
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		consumerPath := f.repos["consumer"]
		failingPath := f.repos["failing"]
		require.NoError(t, os.Remove(filepath.Join(consumerPath, "main.go")))
		require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "package.json"),
			[]byte(`{"name":"app","dependencies":{"p":"^1"}}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(consumerPath, "app.ts"),
			[]byte("export function consumerCaller() { const { exported } = require('p'); return exported(); }\n"), 0o644))
		require.NoError(t, os.Remove(filepath.Join(failingPath, "main.go")))
		require.NoError(t, os.WriteFile(filepath.Join(failingPath, "package.json"),
			[]byte(`{"name":"p","exports":"./index.ts"}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(failingPath, "index.ts"),
			[]byte("export function exported() { return 42; }\n"), 0o644))

		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		reg.Register(languages.NewTypeScriptExtractor())
		require.NoError(t, f.mi.Close(context.Background()))
		seedMI := indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		_, err := seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: failingPath, Name: "failing", Workspace: "shared"})
		require.NoError(t, err)
		require.NoError(t, seedMI.Close(context.Background()))

		entries := []config.RepoEntry{
			{Path: consumerPath, Name: "consumer", Workspace: "shared"},
			{Path: failingPath, Name: "failing", Workspace: "shared"},
		}
		f.state.configManager.Global().ReplaceRepos(entries)
		f.mi = indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
		f.state.multiIndexer = f.mi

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
		f.mi.CompleteStartupRelations()
		require.False(t, f.mi.RelationsPending())

		// Step 1: fail catch-up non-transiently until stopped.
		var attempts atomic.Int32
		prevResolve := resolveRecoveredRepoFn
		resolveRecoveredRepoFn = func(ctx context.Context, mi *indexer.MultiIndexer, prefix string) error {
			if prefix == "failing" {
				attempts.Add(1)
				return errors.New("injected non-transient catch-up failure")
			}
			return prevResolve(ctx, mi, prefix)
		}
		t.Cleanup(func() { resolveRecoveredRepoFn = prevResolve })

		ctrl := &realController{
			graph:         f.g,
			multiIndexer:  f.mi,
			configManager: f.state.configManager,
			logger:        zap.NewNop(),
		}
		ctrl.ready.Store(true)

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})

		// The loop exited after maxNonTransientRepoRetries non-transient
		// failures, and relations stay pending on both MultiIndexer and Probe.
		assert.Equal(t, int32(maxNonTransientRepoRetries), attempts.Load(),
			"catch-up must stop after maxNonTransientRepoRetries non-transient failures")
		assert.True(t, f.mi.RelationsPending(), "stopped catch-up debt must keep RelationsPending set")
		probeStopped, err := ctrl.Probe(t.Context())
		require.NoError(t, err)
		assert.True(t, probeStopped.RelationsPending, "Probe must report RelationsPending=true while stopped debt is owned")

		// Step 2: untrack or replace the repository with no recovery loop
		// running and no reattempt of the stopped catch-up; pending must clear.
		switch action {
		case "untrack":
			f.mi.UntrackRepo("failing")
		case "replace":
			_, err = f.mi.IndexRepo("failing")
			require.NoError(t, err)
		default:
			t.Fatalf("unknown action %q", action)
		}

		assert.Equal(t, int32(maxNonTransientRepoRetries), attempts.Load(),
			"untrack/replacement must clear stopped debt without reattempting catch-up")
		assert.False(t, f.mi.RelationsPending(), "%s must clear stopped recovery relations debt", action)
		probeCleared, err := ctrl.Probe(t.Context())
		require.NoError(t, err)
		assert.False(t, probeCleared.RelationsPending, "Probe must clear RelationsPending after %s", action)
	}

	t.Run("untrack clears stopped debt", func(t *testing.T) {
		runCase(t, "untrack")
	})
	t.Run("replacement clears stopped debt", func(t *testing.T) {
		runCase(t, "replace")
	})
}

// If a same-prefix replacement installs between retryRepoLoad publishing its
// Indexer and retryUnavailableReposLoop binding recovery debt (on either the
// normal path or the ctx-cancel path), BindRecoveryRelationsOwner must detect
// the superseded identity and release immediately rather than binding the old
// recovery's debt to the replacement owner.
func TestFailedRepoRetryReplacementBetweenPublishAndBindDoesNotBindNewOwner(t *testing.T) {
	runCase := func(t *testing.T, cancelBeforeBind bool) {
		t.Helper()
		f := newWarmupWALRetryFixture(t, "consumer", "failing")
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		consumerPath := f.repos["consumer"]
		failingPath := f.repos["failing"]
		require.NoError(t, os.WriteFile(filepath.Join(failingPath, "main.go"),
			[]byte("package failing\n\nfunc Exported() int { return 42 }\n"), 0o644))

		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		require.NoError(t, f.mi.Close(context.Background()))
		seedMI := indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		_, err := seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: failingPath, Name: "failing", Workspace: "shared"})
		require.NoError(t, err)
		require.NoError(t, seedMI.Close(context.Background()))

		entries := []config.RepoEntry{
			{Path: consumerPath, Name: "consumer", Workspace: "shared"},
			{Path: failingPath, Name: "failing", Workspace: "shared"},
		}
		f.state.configManager.Global().ReplaceRepos(entries)
		f.mi = indexer.NewMultiIndexer(f.g, reg, search.NewNull(), f.state.configManager, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, f.mi.Close(context.Background())) })
		f.state.multiIndexer = f.mi

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		var (
			mu           sync.Mutex
			failingCalls int
			publishedIdx *indexer.Indexer
			replacedIdx  *indexer.Indexer
		)
		stubLoads(t, func(loadCtx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
			if entry.Path == failingPath {
				mu.Lock()
				failingCalls++
				n := failingCalls
				mu.Unlock()
				if n <= 2 {
					return "reconcile", walRefusal(entry)
				}
				pathFn, loadErr := real(loadCtx)
				if loadErr == nil {
					// Recovery just installed publishedIdx under mi.mu. Replace
					// the same prefix BEFORE retryRepoLoad returns to
					// FinishRepoLoad / BindRecoveryRelationsOwner.
					publishedIdx = f.mi.GetIndexer("failing")
					_, repErr := f.mi.IndexRepo("failing")
					require.NoError(t, repErr)
					replacedIdx = f.mi.GetIndexer("failing")
					require.NotNil(t, publishedIdx)
					require.NotNil(t, replacedIdx)
					require.NotSame(t, publishedIdx, replacedIdx)
					if cancelBeforeBind {
						cancel()
					}
				}
				return pathFn, loadErr
			}
			return real(loadCtx)
		})

		runWarmup(t, context.Background(), f)
		f.mi.CompleteStartupRelations()
		require.False(t, f.mi.RelationsPending())

		var catchupCalls atomic.Int32
		prevResolve := resolveRecoveredRepoFn
		resolveRecoveredRepoFn = func(rctx context.Context, mi *indexer.MultiIndexer, prefix string) error {
			if prefix == "failing" {
				catchupCalls.Add(1)
			}
			return prevResolve(rctx, mi, prefix)
		}
		t.Cleanup(func() { resolveRecoveredRepoFn = prevResolve })

		ctrl := &realController{
			graph:         f.g,
			multiIndexer:  f.mi,
			configManager: f.state.configManager,
			logger:        zap.NewNop(),
		}
		ctrl.ready.Store(true)

		retryUnavailableReposLoop(ctx, f.state, ctrl, zap.NewNop(), []time.Duration{5 * time.Millisecond})

		require.NotNil(t, replacedIdx, "replacement must have installed between publish and bind")
		assert.Same(t, replacedIdx, f.mi.GetIndexer("failing"), "replacement owner must stay live")
		assert.Zero(t, catchupCalls.Load(), "superseded recovery must not run catch-up against replacement owner")
		assert.False(t, f.mi.RelationsPending(), "old recovery debt must release immediately rather than binding to the replacement owner")
		probe, err := ctrl.Probe(t.Context())
		require.NoError(t, err)
		assert.False(t, probe.RelationsPending, "Probe must report RelationsPending=false when old recovery was already superseded")
	}

	t.Run("normal path", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("ctx cancel path", func(t *testing.T) {
		runCase(t, true)
	})
}
