//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// AdmitsSourcePath tells an edit that got no watcher ticket whether the
// repository tracks its path at all, without needing a started watcher.
func TestAdmitsSourcePathMatchesTheTrackedTree(t *testing.T) {
	root := realTempDir(t)
	outside := realTempDir(t)
	write := func(path string) string {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o644))
		return path
	}
	tracked := write(filepath.Join(root, "pkg", "a.go"))
	excluded := write(filepath.Join(root, "generated", "b.go"))
	foreign := write(filepath.Join(outside, "c.go"))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "linked")))
	throughLink := filepath.Join(root, "linked", "c.go")

	idx := newTestIndexer(graph.New())
	idx.SetRootPath(root)
	idx.SetExcludePatterns([]string{"generated/"})

	require.True(t, idx.AdmitsSourcePath(tracked), "a file of the tracked tree")
	require.False(t, idx.AdmitsSourcePath(excluded), "a file the ignore rules exclude")
	require.False(t, idx.AdmitsSourcePath(foreign), "a file outside the root")
	require.False(t, idx.AdmitsSourcePath(throughLink), "a file reached through a link that leaves the root")
	require.False(t, idx.AdmitsSourcePath(root), "the root itself is not a source file")
	require.False(t, (*Indexer)(nil).AdmitsSourcePath(tracked))

	for _, path := range []string{tracked, excluded, foreign} {
		require.NoError(t, os.Remove(path))
	}
	require.True(t, idx.AdmitsSourcePath(tracked), "a deleted file is still in the tracked tree")
	require.False(t, idx.AdmitsSourcePath(excluded), "deletion does not override ignore rules")
	require.False(t, idx.AdmitsSourcePath(throughLink), "a deleted file cannot escape through a linked parent")
}
