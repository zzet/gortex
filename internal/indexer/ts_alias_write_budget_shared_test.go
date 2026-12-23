package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func requireAliasDigest(t *testing.T, store *store_sqlite.Store, want, step string) {
	t.Helper()
	got, err := store.TSAliasDigest("")
	require.NoError(t, err)
	require.Equal(t, want, got, step)
}

func callsTarget(t *testing.T, g graph.Store, file, fn, target string) bool {
	t.Helper()
	for _, e := range g.GetOutEdges(fnNodeID(t, g, file, fn)) {
		if e.Kind == graph.EdgeCalls && e.To == target {
			return true
		}
	}
	return false
}

// newConcreteMultiIndexer tracks entries in a MultiIndexer over a concrete
// SQLite store, the store shape the folded fence and certificate need.
func newConcreteMultiIndexer(t *testing.T, entries ...config.RepoEntry) (*MultiIndexer, *store_sqlite.Store) {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: entries}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() {
		_ = mi.Close(context.Background())
		_ = store.Close()
	})
	for _, entry := range entries {
		_, err := mi.TrackRepo(entry)
		require.NoError(t, err)
	}
	return mi, store
}
