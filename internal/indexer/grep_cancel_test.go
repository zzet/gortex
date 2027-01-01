//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/search/trigram"
)

// cancelAfterChecksContext is cancelled once the scanner has polled it a
// fixed number of times, which places the cancellation inside the scan.
type cancelAfterChecksContext struct {
	context.Context
	checks int
}

func (c *cancelAfterChecksContext) Err() error {
	if c.checks == 0 {
		return context.Canceled
	}
	c.checks--
	return nil
}

func TestGrepStopsWhenItsRequestIsCancelled(t *testing.T) {
	const files = 40
	newRepo := func(maxLive int) *Indexer {
		root, idx := toolWriteTestIndexer(t, maxLive)
		for i := range files {
			rel := fmt.Sprintf("pkg/f%02d.go", i)
			writeExcludeFixture(t, filepath.Join(root, rel), "needle\n")
			idx.fileMtimes[rel] = 1
		}
		return idx
	}
	idx := newRepo(0)
	warm := newRepo(3)
	require.NotNil(t, warm.warmTrigramSearcher())
	multi := &MultiIndexer{indexers: map[string]*Indexer{"a": idx, "b": newRepo(0)}}
	under := []string{"pkg"}
	skip := map[string]struct{}{"main.go": {}}
	skipByRepo := map[string]map[string]struct{}{"a": skip, "b": skip}

	type grep func(context.Context) ([]trigram.Match, error)
	literal := func(scan func(context.Context) []trigram.Match) grep {
		return func(ctx context.Context) ([]trigram.Match, error) { return scan(ctx), nil }
	}
	for name, scan := range map[string]grep{
		"warm broad text": literal(func(ctx context.Context) []trigram.Match {
			return warm.GrepTextPaths(ctx, "needle", []string{"**/*.go"}, 0)
		}),
		"warm all text except": literal(func(ctx context.Context) []trigram.Match {
			return warm.GrepTextPathsExcept(ctx, "needle", []string{"**"}, skip, 0)
		}),
		"warm broad regexp except": func(ctx context.Context) ([]trigram.Match, error) {
			return warm.GrepRegexpPathsExcept(ctx, "need.e", []string{"*.go"}, skip, 0)
		},
		"text": literal(func(ctx context.Context) []trigram.Match {
			return idx.GrepText(ctx, "needle", 0)
		}),
		"text paths": literal(func(ctx context.Context) []trigram.Match {
			return idx.GrepTextPaths(ctx, "needle", under, 0)
		}),
		"text paths except": literal(func(ctx context.Context) []trigram.Match {
			return idx.GrepTextPathsExcept(ctx, "needle", under, skip, 0)
		}),
		"regexp": func(ctx context.Context) ([]trigram.Match, error) {
			return idx.GrepRegexp(ctx, "need.e", "", 0)
		},
		"regexp paths": func(ctx context.Context) ([]trigram.Match, error) {
			return idx.GrepRegexpPaths(ctx, "need.e", under, 0)
		},
		"regexp paths except": func(ctx context.Context) ([]trigram.Match, error) {
			return idx.GrepRegexpPathsExcept(ctx, "need.e", under, skip, 0)
		},
		"every repo text": literal(func(ctx context.Context) []trigram.Match {
			return multi.GrepText(ctx, "needle", 0)
		}),
		"every repo text except": literal(func(ctx context.Context) []trigram.Match {
			return multi.GrepTextForReposPathsExcept(ctx, "needle", nil, under, nil, skipByRepo, 0)
		}),
		"every repo regexp": func(ctx context.Context) ([]trigram.Match, error) {
			return multi.GrepRegexp(ctx, "need.e", "", 0)
		},
		"every repo regexp paths": func(ctx context.Context) ([]trigram.Match, error) {
			return multi.GrepRegexpPaths(ctx, "need.e", under, 0)
		},
		"every repo regexp except": func(ctx context.Context) ([]trigram.Match, error) {
			return multi.GrepRegexpForReposPathsExcept(ctx, "need.e", nil, under, nil, skipByRepo, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			whole, err := scan(t.Context())
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(whole), files)

			partial, err := scan(&cancelAfterChecksContext{Context: t.Context(), checks: 20})
			require.NoError(t, err)
			require.NotEmpty(t, partial, "matches found before the cancellation are kept")
			require.Less(t, len(partial), files, "files after the cancellation must not be read")
		})
	}

	t.Run("no index is built", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		idx := newRepo(3)
		require.Empty(t, idx.GrepText(ctx, "needle", 0))
		_, err := idx.GrepRegexp(ctx, "need.e", "", 0)
		require.NoError(t, err)
		require.Nil(t, idx.trigramSearcher, "building an index reads every known file")
	})
}
