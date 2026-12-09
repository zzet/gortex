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
	entries := map[string]config.RepoEntry{}
	for _, name := range []string{"a", "b"} {
		root := filepath.Join(f.dir, name)
		require.NoError(t, os.Mkdir(root, 0o700))
		writeFile(t, filepath.Join(root, "go.mod"),
			"module example.com/"+name+"\n\ngo 1.21\n\nrequire github.com/foo/"+name+"dep v1.0.0\n")
		writeFile(t, filepath.Join(root, name+".go"), "package "+name+"\n\nfunc F() {}\n")
		entries[name] = config.RepoEntry{Path: root, Name: name}
	}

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
