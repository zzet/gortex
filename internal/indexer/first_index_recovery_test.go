//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func TestFirstIndexRecoveryZeroChurnEquivalence(t *testing.T) {
	for _, core := range []bool{false, true} {
		for _, batch := range []bool{false, true} {
			t.Run(fmt.Sprintf("core=%t/batch=%t", core, batch), func(t *testing.T) {
				store, db, root, prior := partialColdRecoveryFixture(t, core)
				resumeColdRecoveryFixture(t, store, root, prior, core, batch)
				baseline, baselineDB := newFirstIndexStore(t)
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				idx := newFirstIndexBulkIndexer(t, baseline, "repo")
				if core {
					idx.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
				}
				_, err := idx.IndexCtx(t.Context(), root)
				require.NoError(t, err)
				require.Equal(t, diskBulkSnapshot(t, baselineDB), diskBulkSnapshot(t, db))
				if core {
					state, found, err := store.ContractInputStateContext(t.Context(), "repo", "")
					require.NoError(t, err)
					require.True(t, found)
					require.True(t, state.Accepted)
					baseline, err := store.ContractBoundaryReceiptBaselineContext(t.Context(), "repo", "")
					require.NoError(t, err)
					require.NotNil(t, baseline)
					work, err := store.PendingContractWorkForScopeContext(t.Context(), "repo", "")
					require.NoError(t, err)
					require.NotEmpty(t, work, "core completion must not claim async analysis completed")
				}
			})
		}
	}
}

func TestFirstIndexRecoveryHistoricalMetadataRefusal(t *testing.T) {
	store, _, root, prior := partialColdRecoveryFixture(t, false)
	db, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.Exec("DELETE FROM files WHERE file_path='repo/app.py'")
	require.NoError(t, err)
	counter := &diskBulkCountingExtractor{Extractor: languages.NewPythonExtractor(), paths: make(map[string]int)}
	registry := parser.NewRegistry()
	registry.Register(counter)
	mi := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err = mi.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
	var refused *ColdRecoveryInputError
	require.ErrorAs(t, err, &refused)
	require.Empty(t, counter.paths)
	require.Equal(t, prior, store.LoadFileMtimes("repo"))
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.False(t, found)
}
