package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func partialColdRecoveryFixture(t *testing.T, core bool) (*store_sqlite.Store, *sql.DB, string, map[string]int64) {
	t.Helper()
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	store, db := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "app.py"), "from flask import Flask\napp = Flask(__name__)\n@app.get('/health')\ndef health():\n    return helper()\ndef helper():\n    return 'ok'\n")
	writeFile(t, filepath.Join(root, "test_app.py"), "from app import health\ndef test_health():\n    assert health() == 'ok'\n")
	registry := parser.NewRegistry()
	registry.Register(languages.NewPythonExtractor())
	initial := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, initial.Close(context.Background())) })
	initial.BeginParallelBatch()
	if core {
		initial.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	}
	result, err := initial.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root})
	require.NoError(t, err)
	require.True(t, result.ColdCompletionPending)
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.False(t, found, "parse completion must not certify deferred cold work")
	return store, db, root, store.LoadFileMtimes("repo")
}

func resumeColdRecoveryFixture(t *testing.T, store *store_sqlite.Store, root string, prior map[string]int64, core, batch bool) *MultiIndexer {
	t.Helper()
	counter := &diskBulkCountingExtractor{Extractor: languages.NewPythonExtractor(), paths: make(map[string]int)}
	registry := parser.NewRegistry()
	registry.Register(counter)
	mi := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	if core {
		mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	}
	if batch {
		mi.BeginParallelBatch()
	}
	result, err := mi.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
	require.NoError(t, err)
	require.Zero(t, result.StaleFileCount)
	require.False(t, result.FullRetrack)
	require.Equal(t, batch, result.ColdCompletionPending)
	counter.mu.Lock()
	require.Empty(t, counter.paths, "zero-churn recovery must not language-extract retained files")
	counter.mu.Unlock()
	if batch {
		require.True(t, result.ColdCompletionPending)
		_, found, err := store.GetRepoIndexState("repo")
		require.NoError(t, err)
		require.False(t, found)
		require.NoError(t, mi.RunPreEnrichResolve(t.Context(), map[string]struct{}{"repo": {}}, nil))
		mi.RunDeferredPassesAllResult(t.Context())
		require.NoError(t, mi.RunGlobalResolveContext(t.Context()))
		mi.EndBatchContext(t.Context())
		require.NoError(t, mi.CompleteColdIndexes(t.Context()))
	}
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	return mi
}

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
