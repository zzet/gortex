package indexer

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func setRecoveryMtime(t *testing.T, path string, nanos int64) {
	t.Helper()
	stamp := time.Unix(0, nanos)
	require.NoError(t, os.Chtimes(path, stamp, stamp))
}

type coldRecoveryCancelFinalFTS struct {
	seen   int
	cancel context.CancelFunc
}

func (r *coldRecoveryCancelFinalFTS) Report(stage string, done, _ int) {
	if stage == "building symbol fts" && done == 0 {
		r.seen++
		if r.seen == 2 {
			r.cancel()
		}
	}
}

func TestFirstIndexRecoveryFinalFailureLeavesNoState(t *testing.T) {
	for _, mode := range []string{"state_write", "ref_facts", "final_fts_cancel", "source_change", "superseded"} {
		t.Run(mode, func(t *testing.T) {
			store, _, root, prior := partialColdRecoveryFixture(t, false)
			db, err := sql.Open("sqlite", store.Path())
			require.NoError(t, err)
			defer db.Close()
			if mode == "state_write" {
				_, err = db.Exec("CREATE TRIGGER refuse_recovery_state BEFORE INSERT ON repo_index_state BEGIN SELECT RAISE(ABORT,'injected recovery state error'); END")
				require.NoError(t, err)
			}
			if mode == "ref_facts" {
				_, err = db.Exec("CREATE TRIGGER refuse_recovery_facts BEFORE INSERT ON ref_facts BEGIN SELECT RAISE(ABORT,'injected recovery facts error'); END")
				require.NoError(t, err)
			}
			registry := parser.NewRegistry()
			counter := &diskBulkCountingExtractor{Extractor: languages.NewPythonExtractor(), paths: make(map[string]int)}
			registry.Register(counter)
			mi := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "final_fts_cancel" {
				ctx = progress.WithReporter(ctx, &coldRecoveryCancelFinalFTS{cancel: cancel})
			}
			if mode == "superseded" {
				authority := NewOutputGenerationAuthority(nil)
				mi.SetOutputGenerationAuthority(authority)
				ctx = progress.WithReporter(ctx, &coldRecoveryCancelFinalFTS{cancel: func() {
					next, err := authority.Begin(ctx, OutputEntryIndexFile, mi.indexers["repo"].legacyOutputTarget())
					require.NoError(t, err)
					require.NoError(t, next.Complete())
				}})
			}
			if mode == "source_change" {
				// A source changed without a matching accepted hash is not historical proof.
				path := filepath.Join(root, "app.py")
				writeFile(t, path, "def changed():\n    return 'changed'\n")
				// Preserve the old mtime to exercise content identity rather than the census.
				setRecoveryMtime(t, path, prior["app.py"])
			}
			_, err = mi.ReconcileRepoCtx(ctx, config.RepoEntry{Name: "repo", Path: root}, prior)
			require.Error(t, err)
			if mode == "superseded" {
				require.ErrorIs(t, err, ErrOutputMutationReceiptSuperseded)
			}
			if mode == "state_write" {
				require.ErrorContains(t, err, "injected recovery state error")
			}
			if mode == "ref_facts" {
				require.ErrorContains(t, err, "injected recovery facts error")
			}
			if mode == "final_fts_cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			_, found, stateErr := store.GetRepoIndexState("repo")
			require.NoError(t, stateErr)
			require.False(t, found)
			require.Equal(t, prior, store.LoadFileMtimes("repo"))
			require.Empty(t, counter.paths)
		})
	}
}

func TestFirstIndexRecoveryResetBatchCannotCertify(t *testing.T) {
	store, _, root, prior := partialColdRecoveryFixture(t, false)
	registry := parser.NewRegistry()
	registry.Register(languages.NewPythonExtractor())
	mi := NewMultiIndexer(store, registry, search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	mi.BeginParallelBatch()
	result, err := mi.ReconcileRepoCtx(t.Context(), config.RepoEntry{Name: "repo", Path: root}, prior)
	require.NoError(t, err)
	require.True(t, result.ColdCompletionPending)
	mi.ResetBatch()
	require.ErrorContains(t, mi.CompleteColdIndexes(t.Context()), "batch derivations incomplete")
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.False(t, found)
}
