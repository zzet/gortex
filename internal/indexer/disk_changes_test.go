package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestDiskChangesComparesTheFolderWithTheIndex(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	require.NoError(t, os.MkdirAll(path("pkg"), 0o755))
	for _, name := range []string{"edit.go", "del.go", "old.go", "touch.go", "stable.go", "pkg/edit.go"} {
		writeFile(t, path(name), "package main\n")
	}
	idx := newTestIndexer(graph.New())
	_, err := idx.DiskChanges(t.Context())
	require.ErrorIs(t, err, ErrNoFileRecords)
	_, err = idx.Index(dir)
	require.NoError(t, err)

	changes, err := idx.DiskChanges(t.Context())
	require.NoError(t, err)
	require.Empty(t, changes)

	writeFile(t, path("add.go"), "package main\n")
	writeFile(t, path("picture.unknown"), "not a file the index holds")
	bumpMtime(t, path("edit.go"), "package main\n\nfunc Edit() {}\n")
	bumpMtime(t, path("pkg/edit.go"), "package mine\n") // same length
	require.NoError(t, os.Remove(path("del.go")))
	require.NoError(t, os.Rename(path("old.go"), path("new.go")))
	later := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path("touch.go"), later, later))

	before := idx.FileMtimes()
	changes, err = idx.DiskChanges(t.Context())
	require.NoError(t, err)
	require.Equal(t, []DiskChange{
		{"add.go", DiskFileAdded},
		{"del.go", DiskFileDeleted},
		{"edit.go", DiskFileModified},
		{"new.go", DiskFileAdded},
		{"old.go", DiskFileDeleted},
		{"pkg/edit.go", DiskFileModified},
	}, changes)
	require.Equal(t, before, idx.FileMtimes(), "the comparison must not move the index")

	// What the index publishes is the new baseline.
	require.NoError(t, idx.IndexFile(path("edit.go")))
	changes, err = idx.DiskChanges(t.Context())
	require.NoError(t, err)
	require.NotContains(t, changes, DiskChange{"edit.go", DiskFileModified})
	require.Len(t, changes, 5)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = idx.DiskChanges(ctx)
	require.ErrorIs(t, err, context.Canceled)

	// A root that is gone says nothing about its files.
	require.NoError(t, os.RemoveAll(dir))
	_, err = idx.DiskChanges(t.Context())
	require.Error(t, err)
}

// The keys stay relative to the root when the repository has a prefix.
func TestDiskChangesWithARepositoryPrefix(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.go"), "package main\n")
	idx := newTestIndexer(graph.New())
	idx.SetRepoPrefix("app")
	_, err := idx.Index(dir)
	require.NoError(t, err)

	changes, err := idx.DiskChanges(t.Context())
	require.NoError(t, err)
	require.Empty(t, changes)

	bumpMtime(t, filepath.Join(dir, "a.go"), "package main\n\nvar A int\n")
	changes, err = idx.DiskChanges(t.Context())
	require.NoError(t, err)
	require.Equal(t, []DiskChange{{"a.go", DiskFileModified}}, changes)
}
