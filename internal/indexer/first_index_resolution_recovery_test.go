//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func TestFirstIndexRecoveryChangedResolutionInputs(t *testing.T) {
	root := t.TempDir()
	configPath := aliasRebindFixture(t, root)
	entry := config.RepoEntry{Path: root, Name: "repo"}
	configFile := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{entry}}
	gc.SetConfigPath(configFile)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(configFile)
	require.NoError(t, err)
	idx, store := newSQLiteIndexer(t)
	first := NewMultiIndexer(store, idx.registry, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, first.Close(context.Background())) })
	_, err = first.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	prior := first.FileMtimes("repo")
	require.Equal(t, "repo/old/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	db, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("DELETE FROM repo_index_state WHERE repo_prefix='repo'")
	require.NoError(t, err)
	// The generated resolution input changes independently of the source census;
	// a changed caller forces the interrupted scoped route, not a clean no-op.
	bumpMtime(t, configPath, `{"compilerOptions":{"paths":{"~/*":["new/*"]}}}`)
	caller := filepath.Join(root, "pages/index.ts")
	bumpMtime(t, caller, "import { useRedirect } from '~/auth'\nexport function run() { useRedirect(); return useRedirect() }\n")
	invalidateResolutionInputs(absRootForTest(t, root))
	resumed := NewMultiIndexer(store, idx.registry, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, resumed.Close(context.Background())) })
	result, err := resumed.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)
	require.False(t, result.FullRetrack)
	require.False(t, result.ColdCompletionPending)
	require.Equal(t, "repo/new/auth.ts::useRedirect", callTargetForName(t, store, "repo/pages/index.ts", "run"))
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
}
