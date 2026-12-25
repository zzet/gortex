package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
)

// TestWarmupSkipsHeldUntrackAndLeavesNoLoadRecord pins the startup contract
// for an interrupted untrack that Seed holds back until the daemon is ready:
// warmup must skip the held prefix before ExpectRepos and before loading so it
// never leaves a failed load record behind, and after the post-ready release
// finishes the root must have neither a load record nor a configuration entry.
// The status names the running removal in both processes.
func TestWarmupSkipsHeldUntrackAndLeavesNoLoadRecord(t *testing.T) {
	base := startupPublicationEnv(t)
	goneRoot := startupPublicationRepo(t, base, "held-gone")
	healthyRoot := startupPublicationRepo(t, base, "held-healthy")
	ctx := context.Background()

	// Process 1: track both repositories, then start an untrack of held-gone
	// while a pinned reader keeps its payload cleanup pending, and stop before
	// the cleanup finishes.
	first, err := buildDaemonState(zap.NewNop())
	require.NoError(t, err)
	gone, err := first.lifecycle.Register(ctx, config.RepoEntry{Path: goneRoot, Name: "held-gone"}, indexer.TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, gone.CatalogErr)
	healthy, err := first.lifecycle.Register(ctx, config.RepoEntry{Path: healthyRoot, Name: "held-healthy"}, indexer.TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, healthy.CatalogErr)

	pin := first.lifecycle.ViewLeases().AcquireBaseCorpus(gone.Prefix)
	require.True(t, pin.OwnerPinned())
	out, err := first.lifecycle.Untrack(ctx, goneRoot)
	if err != nil {
		require.ErrorIs(t, err, indexer.ErrRepositoryCleanupPending)
	}
	require.True(t, out.Pending, "untrack finished under a pinned reader")
	labels := func(state *daemonState) map[string]string {
		ctl := &realController{
			graph: state.graph, multiIndexer: state.multiIndexer, lifecycle: state.lifecycle, configManager: state.configManager,
		}
		ctl.ready.Store(true)
		status, err := ctl.Status(ctx)
		require.NoError(t, err)
		out := make(map[string]string)
		for _, row := range status.TrackedRepos {
			out[row.Prefix] = repoStateLabel(row)
		}
		return out
	}
	require.Equal(t, map[string]string{gone.Prefix: "removing", healthy.Prefix: "ok"}, labels(first))
	// Stop the cleanup runtime deterministically before releasing the reader
	// lease so the cleanup worker cannot wake and finish the untrack in this
	// process; Close then drains the released lease without running cleanup.
	first.lifecycle.StopRepositoryCleanupForTest()
	pin.Release()
	first.basePublisher.Close()
	require.NoError(t, first.shared.Close())

	// Process 2: simulate daemon startup with deferred seed retirements and
	// boot-time repo announcement before Seed + warmup.
	second, err := buildDaemonState(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() {
		second.basePublisher.Close()
		second.lifecycle.Close()
		require.NoError(t, second.shared.Close())
	})
	announceConfiguredRepos(second)
	second.lifecycle.EnableDeferredSeedRetirements()
	require.NoError(t, second.lifecycle.Seed(ctx))
	require.True(t, second.lifecycle.RepositoryAdmissionClosed(gone.Prefix))
	require.NotNil(t, second.configManager.Global().FindRepoByPath(goneRoot),
		"held untrack should still be in config before release")

	ready := false
	mw, timings := warmupDaemonStateContext(ctx, second, zap.NewNop(), func() {
		ready = true
	}, nil)
	if mw != nil {
		t.Cleanup(func() { _ = mw.Stop() })
	}
	require.NoError(t, timings.err)
	require.True(t, ready)

	// During the hold (before release), the healthy repository is ready and
	// the held untracked root has no load record (never queued or failed).
	healthyLoad, ok := second.multiIndexer.RepoLoadFor(healthyRoot)
	require.True(t, ok)
	require.Equal(t, indexer.RepoLoadReady, healthyLoad.State)
	if goneLoad, found := second.multiIndexer.RepoLoadFor(goneRoot); found {
		t.Fatalf("held untrack left a load record after warmup: %+v", goneLoad)
	}
	require.NotNil(t, second.configManager.Global().FindRepoByPath(goneRoot),
		"warmup must not have purged the held untrack before release")

	require.Equal(t, map[string]string{gone.Prefix: "removing", healthy.Prefix: "ok"}, labels(second))

	// Release the hold and wait for the interrupted untrack to finish.
	second.lifecycle.ReleaseHeldRepositoryCleanups()
	require.Eventually(t, func() bool {
		return second.configManager.Global().FindRepoByPath(goneRoot) == nil &&
			!second.lifecycle.RepositoryAdmissionClosed(gone.Prefix)
	}, 30*time.Second, 20*time.Millisecond, "held untrack never finished after release")

	if goneLoad, found := second.multiIndexer.RepoLoadFor(goneRoot); found {
		t.Fatalf("released untrack left a load record behind: %+v", goneLoad)
	}
	require.Nil(t, second.configManager.Global().FindRepoByPath(goneRoot),
		"released untrack remained in config")
	require.NotNil(t, second.multiIndexer.GetMetadata(healthy.Prefix),
		"healthy repository lost registration after held untrack finished")
	require.Equal(t, map[string]string{healthy.Prefix: "ok"}, labels(second))
}
