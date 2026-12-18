//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/search/trigram"
)

func TestCheckoutSearcherFullRebuildKeepsTextMutexAvailable(t *testing.T) {
	const stableMarker = "retained-checkout-island"
	const newMarker = "rebuilt-checkout-helper"
	tree := builderTreeA()
	f := newCoordinatorFixture(t)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	worktreeWrite(t, f.worktree, "island.go", tree["island.go"]+"\n// "+stableMarker+"\n")
	coordinatorReconcile(t, c)
	before := f.route()
	require.Positive(t, before.DirtyGenerationID)
	retained, err := c.textSearcher(t.Context())
	require.NoError(t, err)
	require.Equal(t, textRebuildFirstUse, c.textSearchStats().Last)

	// An older cached route can lack a usable manifest. Exercise that full
	// fallback after a real route publication over ordinary regular files.
	c.textMu.Lock()
	hadManifest := c.textState.hasManifest
	c.textState.hasManifest = false
	c.textMu.Unlock()
	require.True(t, hadManifest, "the fixture must first warm a qualified searcher")
	worktreeWrite(t, f.worktree, "helper.go", tree["helper.go"]+"\n// "+newMarker+"\n")
	coordinatorReconcile(t, c)
	after := f.route()
	require.Equal(t, before.CommitGenerationID, after.CommitGenerationID)
	require.Positive(t, after.DirtyGenerationID)
	require.NotEqual(t, before.DirtyGenerationID, after.DirtyGenerationID)

	type buildInput struct {
		root  string
		paths []string
	}
	started := make(chan buildInput, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(release) }) }
	starts := 0
	build := func(root string, paths []string) *trigram.Searcher {
		starts++
		if starts == 1 {
			started <- buildInput{root: root, paths: paths}
		}
		<-release
		return trigram.Build(root, paths)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(func() {
		cancel()
		resume()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("checkout search did not join after releasing the builder")
		}
	})
	var result *trigram.Searcher
	var buildErr error
	go func() {
		defer close(done)
		result, buildErr = c.textSearcherAttempt(ctx, false, build)
	}()
	select {
	case input := <-started:
		require.Equal(t, f.worktree, input.root)
		require.Contains(t, input.paths, "helper.go")
		for _, path := range input.paths {
			info, err := os.Lstat(filepath.Join(input.root, path))
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular(), "build input %q must be a regular file", path)
		}
	case <-done:
		t.Fatalf("search returned without entering the full builder: %v", buildErr)
	case <-ctx.Done():
		t.Fatal("search did not enter the full builder")
	}

	require.Equal(t, []string{"island.go"}, grepPaths(retained.Grep(stableMarker, 0)))
	if c.textMu.TryLock() {
		stillRetained := c.textIndex == retained
		c.textMu.Unlock()
		require.True(t, stillRetained, "the incomplete build replaced the retained searcher")
	} else {
		t.Error("full checkout text build held textMu while its builder was paused")
	}

	resume()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("search did not finish after releasing the builder")
	}
	require.NoError(t, buildErr)
	require.NotSame(t, retained, result)
	require.Equal(t, []string{"helper.go"}, grepPaths(result.Grep(newMarker, 0)))
	require.Equal(t, 1, starts)
	require.Equal(t, textRebuildNoManifest, c.textSearchStats().Last)
}
