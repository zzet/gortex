//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/progress"
)

type countingReporter struct{ n atomic.Int64 }

func (r *countingReporter) Report(string, int, int) { r.n.Add(1) }

// TestIndexRepoCtxCancelledBeforeStartKeepsTheRepository: a cancelled
// index_repository call must not start the re-index. IndexRepo evicts the
// repository's rows before rebuilding them, so the only safe place to stop
// is before that; the repository's existing rows stay in place.
func TestIndexRepoCtxCancelledBeforeStartKeepsTheRepository(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	root := f.gitRepo("cancelrepo")
	writeFile(t, filepath.Join(root, "kept.go"), "package main\nfunc Kept() {}\n")
	_, err := f.lc.Register(t.Context(), config.RepoEntry{Path: root, Name: "cancelrepo"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NotEmpty(t, f.store.GetFileNodes("cancelrepo/kept.go"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := f.mi.IndexRepoCtx(ctx, "cancelrepo")
	require.True(t, errors.Is(err, context.Canceled), "err = %v", err)
	require.Nil(t, result)
	require.NotEmpty(t, f.store.GetFileNodes("cancelrepo/kept.go"),
		"a cancelled call must leave the repository's rows in place")
}

// TestIndexRepoCtxReportsProgress: the multi-repo index_repository path
// carries the caller's progress reporter into the re-index, so a client
// that sent a progressToken hears progress the way the single-repo path
// already did.
func TestIndexRepoCtxReportsProgress(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	root := f.gitRepo("progressrepo")
	writeFile(t, filepath.Join(root, "a.go"), "package main\nfunc A() {}\n")
	_, err := f.lc.Register(t.Context(), config.RepoEntry{Path: root, Name: "progressrepo"}, TrackSourceCLI)
	require.NoError(t, err)

	reporter := &countingReporter{}
	_, err = f.mi.IndexRepoCtx(progress.WithReporter(t.Context(), reporter), "progressrepo")
	require.NoError(t, err)
	require.Positive(t, reporter.n.Load(), "the re-index reported no progress")
	require.NotEmpty(t, f.store.GetFileNodes("progressrepo/a.go"))
}
