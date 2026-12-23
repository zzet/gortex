//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// A file saved after a restart gets the search text a whole index gives it:
// without the project's own name, which every path under it repeats.
func TestSaveAfterRestartKeepsProjectNameOutOfSearchText(t *testing.T) {
	root := t.TempDir()
	hub := filepath.Join(root, "widget", "hub.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(hub), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/widget\n"), 0o600))
	require.NoError(t, os.WriteFile(hub, []byte("package p\n\nfunc One() {}\n"), 0o600))
	entry := config.RepoEntry{Path: root, Name: "repo"}
	newIndexer := func(store *store_sqlite.Store) *MultiIndexer {
		cm := newTestConfigManager(t)
		cm.Global().ReplaceRepos([]config.RepoEntry{entry})
		return NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	}
	index := func(path string) (*MultiIndexer, *store_sqlite.Store) {
		store, err := store_sqlite.Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		mi := newIndexer(store)
		_, err = mi.IndexAll()
		require.NoError(t, err)
		mi.ResetBatch()
		return mi, store
	}
	searchText := func(path string) map[string]string {
		db, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		rows, err := db.Query(`SELECT node_id, tokens FROM symbol_fts`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		out := map[string]string{}
		for rows.Next() {
			var id, tokens string
			require.NoError(t, rows.Scan(&id, &tokens))
			out[id] = tokens
		}
		require.NoError(t, rows.Err())
		return out
	}

	saved := filepath.Join(t.TempDir(), "saved.sqlite")
	mi, store := index(saved)
	mtimes := mi.GetIndexer("repo").FileMtimes()

	restarted := newIndexer(store)
	_, err := restarted.ReconcileRepoCtx(context.Background(), entry, mtimes)
	require.NoError(t, err)
	restarted.ResetBatch()

	require.NoError(t, os.WriteFile(hub, []byte("package p\n\nfunc One() {}\n\nfunc Two() {}\n"), 0o600))
	at := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(hub, at, at))
	_, err = restarted.IncrementalReindexRepo("repo", []string{hub})
	require.NoError(t, err)

	whole := filepath.Join(t.TempDir(), "whole.sqlite")
	index(whole)
	want := searchText(whole)
	require.Contains(t, want, "repo/widget/hub.go::Two")
	require.Equal(t, want, searchText(saved))
}
