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
		d1        []reach.Entry
		hit       bool
		truncated bool
	}
	midLookupCh := make(chan reachResult, 1)
	go func() {
		d1, _, _, hit, truncated := reach.LookupContext(ctx, f.g, "failing/index.ts::exported")
		midLookupCh <- reachResult{d1: d1, hit: hit, truncated: truncated}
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
		require.False(t, res.truncated)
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
