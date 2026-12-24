package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
)

// An untrack of a repository that warmup has already loaded must not wait for
// warmup to finish loading every other repository, and warmup must not leave
// any of the untracked repository behind once it does finish.
func TestUntrackDuringWarmupDoesNotWaitForWarmup(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "a", "b")
	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		Graph: f.g, MultiIndexer: f.mi, ConfigManager: f.state.configManager, Logger: zap.NewNop(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lifecycle.Close()) })

	aLoaded := make(chan struct{})
	bStarted := make(chan struct{})
	releaseB := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseB) }) }
	t.Cleanup(release)
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, _ int, real func(context.Context) (string, error)) (string, error) {
		if entry.Path == f.repos["a"] {
			defer close(aLoaded)
			return real(ctx)
		}
		// b holds the warmup's parse phase open until the test releases it.
		<-aLoaded
		close(bStarted)
		select {
		case <-releaseB:
		case <-ctx.Done():
			return "track", ctx.Err()
		}
		return real(ctx)
	})

	warmupDone := make(chan struct{})
	go func() {
		defer close(warmupDone)
		runWarmup(t, context.Background(), f)
	}()
	<-bStarted
	require.NotNil(t, f.mi.GetMetadata("a"), "a is loaded before b holds the warmup")

	preview, err := lifecycle.PreviewUntrack(t.Context(), f.repos["a"])
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, untrackErr := lifecycle.ApplyConfirmedUntrack(ctx, preview)
	elapsed := time.Since(start)
	t.Logf("untrack of a loaded repository while warmup holds another took %s", elapsed)
	require.NoError(t, untrackErr, "untrack must not wait for warmup to finish loading other repositories")
	assert.Nil(t, f.mi.GetMetadata("a"))

	release()
	<-warmupDone
	assert.Nil(t, f.mi.GetMetadata("a"), "warmup must not re-register an untracked repository")
	assert.Empty(t, f.g.GetRepoNodes("a"), "warmup must not leave nodes of an untracked repository")
	assert.Empty(t, f.g.GetRepoEdges("a"), "warmup must not leave edges of an untracked repository")
	for _, entry := range f.state.configManager.Global().ReposSnapshot() {
		assert.NotEqual(t, f.repos["a"], entry.Path, "untrack removes the configured entry")
	}
	assert.NotNil(t, f.mi.GetMetadata("b"))
	assert.NotEmpty(t, f.g.GetRepoNodes("b"))
}

func TestDaemonStatusReportsConfirmedUntrackDuringDrain(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "a")
	var source strings.Builder
	source.WriteString("package a\n")
	for n := range 1100 {
		fmt.Fprintf(&source, "func Node%04d() {}\n", n)
	}
	require.NoError(t, os.WriteFile(filepath.Join(f.repos["a"], "main.go"), []byte(source.String()), 0o644))
	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		Graph: f.g, MultiIndexer: f.mi, ConfigManager: f.state.configManager, Logger: zap.NewNop(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lifecycle.Close()) })
	_, err = lifecycle.Register(t.Context(), config.RepoEntry{Path: f.repos["a"], Name: "a"}, indexer.TrackSourceMCP)
	require.NoError(t, err)
	ctl := &realController{
		graph: f.g, multiIndexer: f.mi, lifecycle: lifecycle, configManager: f.state.configManager,
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	atChunk := sync.OnceFunc(func() {
		close(entered)
		<-resume
	})
	restore := store_sqlite.SetBaseDrainChunkHookForTest(func(prefix, phase string, _ int) {
		if prefix == "a" && phase == "unreferenced_nodes" {
			atChunk()
		}
	})
	t.Cleanup(restore)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	joined := make(chan struct{})
	var removeErr error
	t.Cleanup(func() {
		unblock()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("daemon untrack did not join")
		}
	})
	go func() {
		defer close(joined)
		_, removeErr = ctl.Untrack(ctx, daemon.UntrackParams{PathOrPrefix: f.repos["a"], Confirm: true})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("daemon untrack never reached a committed drain chunk")
	}

	// Startup can publish a fresh config snapshot while the drained
	// repository is already withdrawn and its cleanup still owns progress.
	require.Empty(t, f.state.configManager.Global().ReposSnapshot())
	announceConfiguredRepos(f.state)

	status, err := ctl.Status(ctx)
	require.NoError(t, err)
	require.Len(t, status.TrackedRepos, 1)
	row := status.TrackedRepos[0]
	require.True(t, row.Untracking)
	require.True(t, row.Unloaded)
	require.Equal(t, "unreferenced_nodes", row.UntrackPhase)
	require.NotNil(t, row.UntrackRowsLeft)
	require.Positive(t, *row.UntrackRowsLeft)
	probe, err := ctl.Probe(ctx)
	require.NoError(t, err)
	require.Empty(t, probe.TrackedRepos)
	require.NotNil(t, probe.LoadedRoots)
	require.Empty(t, *probe.LoadedRoots)
	require.Len(t, probe.UntrackingRepos, 1)
	require.True(t, pendingUntrackTarget(probe, f.repos["a"]))
	require.True(t, pendingUntrackTarget(probe, "a"))
	require.False(t, pendingUntrackTarget(probe, filepath.Join(f.repos["a"], "main.go")))
	require.False(t, pendingUntrackTarget(probe, filepath.Join(filepath.Dir(f.repos["a"]), "foreign")))

	unblock()
	select {
	case <-joined:
		require.NoError(t, removeErr)
	case <-ctx.Done():
		t.Fatal("daemon untrack did not finish")
	}
	status, err = ctl.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.TrackedRepos)
	// The prior probe can be stale by the time the retry reaches the control
	// socket. It must not turn into a newly tracked owner's regular untrack.
	_, err = lifecycle.Register(ctx, config.RepoEntry{Path: f.repos["a"], Name: "a"}, indexer.TrackSourceMCP)
	require.NoError(t, err)
	_, err = ctl.Untrack(ctx, daemon.UntrackParams{PathOrPrefix: f.repos["a"], PendingOnly: true})
	require.ErrorIs(t, err, indexer.ErrCheckoutNotTracked)
	require.NotNil(t, f.mi.GetMetadata("a"))

}
