//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/search/trigram"
)

func TestGrepTextPathsRepeatedScopeDoesNotWarmOrEvictTrigramCache(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(root+"/scope", 0o755))
	writeTestFile(t, root+"/outside.txt", "needle outside\n")
	writeTestFile(t, root+"/scope/a.txt", "needle first\nneedle second\n")
	writeTestFile(t, root+"/scope/b.txt", "unmatched\nneedle third\n")
	writeTestFile(t, root+"/scope-other.txt", "needle prefix lookalike\n")
	paths := []string{"outside.txt", "scope-other.txt", "scope/a.txt", "scope/b.txt"}
	known := make(map[string]int64, len(paths))
	for _, path := range paths {
		known[path] = 1
	}
	budget := newTrigramBudget(time.Hour, 1, -1)
	budget.afterFunc = nil
	other := &Indexer{}
	released := false
	budget.touch(other, func() { released = true }, 0)
	idx := &Indexer{rootPath: root, fileMtimes: known, trigramBudgetOverride: budget}

	// Compare the complete scoped result and its ordered limit against the
	// actual indexed search, while exercising the third-demand promotion seam.
	reference := trigram.Build(root, paths)
	want := reference.GrepPaths("needle", []string{"scope"}, 0)
	require.Len(t, want, 3)
	for request := 0; request < 4; request++ {
		require.Equal(t, want, idx.GrepTextPaths(t.Context(), "needle", []string{"scope"}, 0))
		require.Nil(t, idx.trigramSearcher, "scoped request %d must not build the repository cache", request+1)
	}
	require.Equal(t, want[:2], idx.GrepTextPaths(t.Context(), "needle", []string{"scope"}, 2))
	require.Equal(t, want, idx.GrepTextPaths(t.Context(), "needle", []string{"scope/*.txt"}, 0))
	require.Len(t, idx.GrepTextPaths(t.Context(), "needle", []string{"**/*.txt"}, 0), 5)
	require.False(t, released, "a scoped search must not evict another repository's cache")
	require.Equal(t, 1, budget.live())
	require.NotContains(t, budget.demand, idx, "scoped requests must not promote whole-repository demand")

	writeTestFile(t, root+"/scope/a.txt", "needle changed\n")
	require.Equal(t, []trigram.Match{
		{Path: "scope/a.txt", Line: 1, Text: "needle changed"},
		{Path: "scope/b.txt", Line: 2, Text: "needle third"},
	}, idx.GrepTextPaths(t.Context(), "needle", []string{"scope"}, 0))
	require.Nil(t, idx.trigramSearcher)
}

func TestGrepTextPathsUsesCurrentCacheForBroadGlobs(t *testing.T) {
	root, idx := toolWriteTestIndexer(t, 3)
	// A match-all alternative is unscoped, including normal cache admission.
	requireOneMatch(t, idx.GrepTextPaths(t.Context(), "Original", []string{"other.go", "**"}, 1), "main.go", 3)
	built := idx.trigramSearcher
	require.NotNil(t, built)

	writeTestFile(t, root+"/main.go", "toolWrite\n")
	idx.noteToolWrite("main.go")
	requireOneMatch(t, idx.GrepTextPaths(t.Context(), "toolWrite", []string{"**/*.go"}, 1), "main.go", 1)
	require.Empty(t, idx.toolWrites.snapshot(), "the warm cache must consume the tracked write")
	require.Same(t, built, idx.trigramSearcher)

	writeTestFile(t, root+"/main.go", "newBytes\n")
	requireOneMatch(t, idx.GrepTextPaths(t.Context(), "newBytes", []string{"main.go"}, 1), "main.go", 1)
	idx.indexGen.Add(1)
	requireOneMatch(t, idx.GrepTextPaths(t.Context(), "newBytes", []string{"*.go"}, 1), "main.go", 1)
	require.Same(t, built, idx.trigramSearcher, "a stale cache must be bypassed, not rebuilt")
}

func BenchmarkGrepTextPathsWarmMiss(b *testing.B) {
	root := b.TempDir()
	require.NoError(b, os.Mkdir(root+"/pkg", 0o755))
	const files = 2048
	known := make(map[string]int64, files)
	content := []byte("package pkg\n\nfunc Example() int { return 42 }\n")
	for i := range files {
		rel := fmt.Sprintf("pkg/source%04d.go", i)
		require.NoError(b, os.WriteFile(root+"/"+rel, content, 0o644))
		known[rel] = 1
	}
	now := time.Now()
	idx := &Indexer{rootPath: root, fileMtimes: known, trigramBudgetOverride: newTestTrigramBudget(time.Hour, 1, &now)}
	require.NotNil(b, idx.warmTrigramSearcher())
	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{"unscoped", nil},
		{"all", []string{"**"}},
		{"go", []string{"**/*.go"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := idx.GrepTextPaths(b.Context(), "absentIdentifier", tc.paths, 1); len(got) != 0 {
					b.Fatalf("unexpected result: %+v", got)
				}
			}
		})
	}
}
