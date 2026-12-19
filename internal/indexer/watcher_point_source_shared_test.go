package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func pointSourceProofFixture(t *testing.T) (string, *Indexer, *store_sqlite.Store) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package p\nfunc Stable() {}\n"), 0600))
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	idx := newTestIndexer(store)
	t.Cleanup(idx.Close) // registered after SQLite: join extraction workers before store close
	idx.SetRootPath(root)
	_, err = idx.Index(root)
	require.NoError(t, err)
	require.NoError(t, idx.IndexFile(path))
	require.True(t, idx.indexedFileReceiptMatches(path))
	return path, idx, store
}
