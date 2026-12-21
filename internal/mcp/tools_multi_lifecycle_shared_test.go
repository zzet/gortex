package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// newCatalogMCPServer builds a Server over a real sqlite store, which is
// what gives it a checkout catalog. The in-memory graph used elsewhere has
// none, so only this shape can show the tools recording identities.
func newCatalogMCPServer(t *testing.T) (*Server, *indexer.MultiIndexer, *store_sqlite.Catalog, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	store, err := store_sqlite.Open(filepath.Join(dir, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	reg := testRegistry()
	mi := indexer.NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	eng := query.NewEngine(store)
	singleton := indexer.New(store, reg, config.IndexConfig{}, zap.NewNop())
	srv := NewServer(eng, store, singleton, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	// Any tool call that reconciles a family leaves a build loop running for
	// every automatic checkout it found. Registered last so LIFO cleanup runs
	// it first: a coordinator may be part way through a build against this
	// store, and closing the store — or unlinking the directory holding it —
	// under a live build is the one teardown order that turns a background
	// write into a failure.
	t.Cleanup(func() {
		if srv.lifecycle != nil {
			_ = srv.lifecycle.Close()
		}
	})

	watcher, err := indexer.NewMultiWatcher(mi, map[string]config.WatchConfig{}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, watcher.Start())
	srv.lifecycle.SetWatcherSource(func() indexer.RepoWatcher { return watcher })
	t.Cleanup(func() {
		srv.lifecycle.SetWatcherSource(nil)
		require.NoError(t, watcher.Stop())
	})

	srv.PublishReadiness("ready", true, nil)
	return srv, mi, store.Catalog(), dir
}
