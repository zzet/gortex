package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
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
