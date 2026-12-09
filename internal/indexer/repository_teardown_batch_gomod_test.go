package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// The warmup's deferred go.mod drain snapshots the registered repositories
// before it writes their dependency nodes. A repository untracked after that
// snapshot must not get its dependency nodes back from the drain.
func TestDeferredGoModDrainSkipsRepositoryUntrackedInBatch(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entries := goModUntrackRepos(t, f)
	var untrackElapsed time.Duration
	afterDeferredGoModSnapshot = func() {
		preview, err := f.lc.PreviewUntrack(ctx, entries["a"].Path)
		require.NoError(t, err)
		start := time.Now()
		_, err = f.lc.ApplyConfirmedUntrack(ctx, preview)
		untrackElapsed = time.Since(start)
		require.NoError(t, err)
		require.Empty(t, f.store.GetRepoNodes("a"))
	}
	t.Cleanup(func() { afterDeferredGoModSnapshot = nil })

	f.mi.BeginParallelBatch()
	defer f.mi.ResetBatch()
	require.NoError(t, f.mi.RunRepositoryTopologyBatch(ctx, func(batchCtx context.Context) error {
		for _, name := range []string{"a", "b"} {
			if _, err := f.mi.TrackRepoCtx(batchCtx, entries[name]); err != nil {
				return err
			}
		}
		f.mi.RunDeferredGoModAll()
		return nil
	}))
	t.Logf("untrack inside the warmup go.mod drain took %s", untrackElapsed)

	require.Nil(t, f.mi.GetMetadata("a"))
	for _, node := range f.store.GetRepoNodes("a") {
		t.Errorf("untracked repository a has node %s (%s) after the drain", node.ID, node.Kind)
	}
	var bDep bool
	for _, node := range f.store.GetRepoNodes("b") {
		bDep = bDep || strings.Contains(node.ID, "github.com/foo/bdep")
	}
	require.True(t, bDep, "the drain still materializes b's dependency")
}

func goModUntrackRepos(t *testing.T, f *lifecycleFixture) map[string]config.RepoEntry {
	t.Helper()
	entries := map[string]config.RepoEntry{}
	for _, name := range []string{"a", "b"} {
		root := filepath.Join(f.dir, name)
		require.NoError(t, os.Mkdir(root, 0o700))
		writeFile(t, filepath.Join(root, "go.mod"),
			"module example.com/"+name+"\n\ngo 1.21\n\nrequire github.com/foo/"+name+"dep v1.0.0\n")
		writeFile(t, filepath.Join(root, name+".go"), "package "+name+"\n\nfunc F() {}\n")
		entries[name] = config.RepoEntry{Path: root, Name: name}
	}
	return entries
}

// After the warmup batch ends, warmup stays in deferred-resolve mode and runs
// the go.mod drain again before resolving. An untrack landing while that drain
// is about to write a repository's dependency nodes must not leave them behind:
// the drain step owns the repository's lane, so the untrack runs after it.
func TestDeferredGoModDrainOutsideBatchOrdersAgainstUntrack(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entries := goModUntrackRepos(t, f)

	f.mi.BeginParallelBatch()
	defer f.mi.ResetBatch()
	for _, name := range []string{"a", "b"} {
		_, err := f.mi.TrackRepoCtx(ctx, entries[name])
		require.NoError(t, err)
	}
	preview, err := f.lc.PreviewUntrack(ctx, entries["a"].Path)
	require.NoError(t, err)

	untrackDone := make(chan error, 1)
	beforeDeferredGoModWrite = func(prefix string) {
		if prefix != "a" {
			return
		}
		go func() {
			_, err := f.lc.ApplyConfirmedUntrack(ctx, preview)
			untrackDone <- err
		}()
		// Give the untrack every chance to run before the write. It must wait
		// for this step instead of purging underneath it.
		select {
		case err := <-untrackDone:
			untrackDone <- err
		case <-time.After(500 * time.Millisecond):
		}
	}
	t.Cleanup(func() { beforeDeferredGoModWrite = nil })

	f.mi.RunDeferredGoModAll()
	require.NoError(t, <-untrackDone)

	require.Nil(t, f.mi.GetMetadata("a"))
	for _, node := range f.store.GetRepoNodes("a") {
		t.Errorf("untracked repository a has node %s (%s) after the drain", node.ID, node.Kind)
	}
}
