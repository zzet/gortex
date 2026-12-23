//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

// Retained progress the accepted inputs cannot prove is neither served nor
// resumed. The restart re-tracks the repository from source and says why,
// instead of leaving it unloaded on every start.
func TestFirstIndexRecoveryUnprovenProgressRetracks(t *testing.T) {
	for _, mode := range []string{"missing_metadata", "source_change"} {
		t.Run(mode, func(t *testing.T) {
			store, _, root, prior := partialColdRecoveryFixture(t, false)
			switch mode {
			case "missing_metadata":
				db, err := sql.Open("sqlite", store.Path())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				_, err = db.Exec("DELETE FROM files WHERE file_path='repo/app.py'")
				require.NoError(t, err)
			case "source_change":
				// A source changed without a matching accepted hash is not
				// historical proof. The old mtime keeps the census clean, so
				// only content identity can catch it.
				path := filepath.Join(root, "app.py")
				writeFile(t, path, "def changed():\n    return 'changed'\n")
				setRecoveryMtime(t, path, prior["app.py"])
			}
			counter := &diskBulkCountingExtractor{Extractor: languages.NewPythonExtractor(), paths: make(map[string]int)}
			registry := parser.NewRegistry()
			registry.Register(counter)
			core, logs := observer.New(zap.InfoLevel)
			mi := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.New(core))
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			result, err := mi.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
			require.NoError(t, err)
			require.True(t, result.FullRetrack)
			require.False(t, result.ColdCompletionPending)
			route, reason := reconcileRoute(t, logs)
			require.Equal(t, "full_retrack", route)
			require.Equal(t, recoveryReasonColdInputsRefused, reason)
			counter.mu.Lock()
			require.NotEmpty(t, counter.paths, "the re-track must extract from source")
			counter.mu.Unlock()
			_, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			require.True(t, found)
			_, retrack := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
			require.False(t, retrack, "the re-track must end the first-index record")
			if mode == "source_change" {
				require.NotNil(t, store.GetNode("repo/app.py::changed"), "the re-track must serve the current source")
			}
		})
	}
}

// A cold first index that completed, directly or through a recovered batch,
// leaves nothing outstanding: the next start is a census no-op.
func TestFirstIndexColdCompletionCleanRestartIsNoop(t *testing.T) {
	for _, mode := range []string{"direct", "recovered_direct", "recovered_batch"} {
		t.Run(mode, func(t *testing.T) {
			var (
				store *store_sqlite.Store
				root  string
				prior map[string]int64
			)
			switch mode {
			case "direct":
				store, _ = newFirstIndexStore(t)
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				root = t.TempDir()
				writeFile(t, filepath.Join(root, "app.py"), "def value():\n    return 1\n")
				registry := parser.NewRegistry()
				registry.Register(languages.NewPythonExtractor())
				initial := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
				t.Cleanup(func() { require.NoError(t, initial.Close(context.Background())) })
				result, err := initial.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root})
				require.NoError(t, err)
				require.False(t, result.ColdCompletionPending)
				prior = store.LoadFileMtimes("repo")
			case "recovered_direct", "recovered_batch":
				store, _, root, prior = partialColdRecoveryFixture(t, false)
				resumeColdRecoveryFixture(t, store, root, prior, false, mode == "recovered_batch")
				prior = store.LoadFileMtimes("repo")
			}
			require.Empty(t, store.RepoWork("repo"), "a completed cold first index left work outstanding")

			registry := parser.NewRegistry()
			registry.Register(languages.NewPythonExtractor())
			core, logs := observer.New(zap.InfoLevel)
			restarted := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.New(core))
			t.Cleanup(func() { require.NoError(t, restarted.Close(context.Background())) })
			result, err := restarted.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
			require.NoError(t, err)
			route, reason := reconcileRoute(t, logs)
			require.Equal(t, "census_noop", route)
			require.Empty(t, reason)
			require.False(t, result.FullRetrack)
			require.False(t, result.ColdCompletionPending)
		})
	}
}
