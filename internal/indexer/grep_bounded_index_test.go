//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func requireLiteral(t *testing.T, idx *Indexer, literal, route, path string, line int) {
	t.Helper()
	matches, incomplete, got := idx.grepLiteralBounded(t.Context(), literal, 10, 0)
	require.Equal(t, route, got)
	require.False(t, incomplete)
	requireOneMatch(t, matches, path, line)
}

func waitForTrigramRefresh(t *testing.T, idx *Indexer) {
	t.Helper()
	require.Eventually(t, func() bool { return !idx.trigramRefreshing.Load() }, 30*time.Second, time.Millisecond)
}

func TestGrepLiteralBoundedPatchesAFewChangedFiles(t *testing.T) {
	dir, idx := toolWriteTestIndexer(t, 3)
	require.NotNil(t, idx.warmTrigramSearcher())
	built := idx.trigramSearcher

	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc Renamed() int { return 0 }\n")
	idx.noteTrigramDirty("main.go")
	idx.indexGen.Add(1)
	// Written by a tool just now: no pass has read it yet.
	writeTestFile(t, filepath.Join(dir, "added.go"), "package main\n\nfunc JustWritten() {}\n")
	idx.noteToolWrite("added.go")

	requireLiteral(t, idx, "Renamed", boundedRoutePatchedIndex, "main.go", 3)
	requireLiteral(t, idx, "JustWritten", boundedRouteIndex, "added.go", 3)
	matches, _, route := idx.grepLiteralBounded(t.Context(), "Original", 10, 0)
	require.Equal(t, boundedRouteIndex, route)
	require.Empty(t, matches, "the replaced line is gone")
	require.Same(t, built, idx.trigramSearcher)
	require.False(t, idx.trigramRefreshing.Load())
}

// A search that runs out of time while patching keeps what it patched, and
// must not mark the index as current.
func TestGrepLiteralBoundedStopsPatchingAtItsDeadline(t *testing.T) {
	dir, idx := toolWriteTestIndexer(t, 3)
	require.NotNil(t, idx.warmTrigramSearcher())
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc Renamed() int { return 0 }\n")
	idx.noteTrigramDirty("main.go")
	idx.indexGen.Add(1)

	expired, cancel := context.WithCancel(t.Context())
	cancel()
	matches, incomplete, route := idx.grepLiteralBounded(expired, "Renamed", 10, 0)
	require.Empty(t, matches)
	require.True(t, incomplete)
	require.Equal(t, boundedRouteOutdated, route)
	require.Contains(t, idx.trigramDirty, "main.go")
	require.False(t, idx.hasWarmTrigramSearcher())

	requireLiteral(t, idx, "Renamed", boundedRoutePatchedIndex, "main.go", 3)
}

func TestGrepLiteralBoundedLeavesLargeChangesToTheBackground(t *testing.T) {
	dir, idx := toolWriteTestIndexer(t, 3)
	require.NotNil(t, idx.warmTrigramSearcher())
	changed := make([]string, boundedPatchLimit+1)
	for i := range changed {
		changed[i] = fmt.Sprintf("file%02d.go", i)
		writeTestFile(t, filepath.Join(dir, changed[i]), fmt.Sprintf("package main\n\nfunc Changed%02d() {}\n", i))
		idx.fileMtimes[changed[i]] = 1
	}
	idx.noteTrigramDirty(changed...)
	idx.indexGen.Add(1)

	requireLiteral(t, idx, "Changed03", boundedRouteOutdated, "file03.go", 3)
	waitForTrigramRefresh(t, idx)
	requireLiteral(t, idx, "Changed04", boundedRouteIndex, "file04.go", 3)
}

func TestGrepLiteralBoundedEarnsABackgroundIndex(t *testing.T) {
	t.Run("on repeated demand", func(t *testing.T) {
		_, idx := toolWriteTestIndexer(t, 3)
		idx.trigramBudgetOverride.promoteAfter = 3
		for range 2 {
			requireLiteral(t, idx, "Original", boundedRouteNoIndex, "main.go", 3)
			require.False(t, idx.trigramRefreshing.Load())
			require.Nil(t, idx.trigramSearcher)
		}
		requireLiteral(t, idx, "Original", boundedRouteNoIndex, "main.go", 3)
		waitForTrigramRefresh(t, idx)
		requireLiteral(t, idx, "Original", boundedRouteIndex, "main.go", 3)
		require.Equal(t, 1, idx.trigramBudgetOverride.live())
	})

	t.Run("never when builds are off", func(t *testing.T) {
		_, idx := toolWriteTestIndexer(t, 0)
		for range 4 {
			requireLiteral(t, idx, "Original", boundedRouteNoIndex, "main.go", 3)
		}
		require.False(t, idx.trigramRefreshing.Load())
		require.Nil(t, idx.trigramSearcher)
	})

	t.Run("never once the indexer is closed", func(t *testing.T) {
		_, idx := toolWriteTestIndexer(t, 3)
		idx.extractionLifecycle.closeAndWait()
		requireLiteral(t, idx, "Original", boundedRouteNoIndex, "main.go", 3)
		require.False(t, idx.trigramRefreshing.Load())
		require.Nil(t, idx.trigramSearcher)
	})
}

// A build holds the lock for a whole corpus read. A search that has only
// milliseconds scans files instead of waiting it out.
func TestGrepLiteralBoundedDoesNotWaitForABuild(t *testing.T) {
	_, idx := toolWriteTestIndexer(t, 3)
	idx.trigramMu.Lock()
	requireLiteral(t, idx, "Original", boundedRouteIndexBusy, "main.go", 3)
	idx.trigramMu.Unlock()
}
