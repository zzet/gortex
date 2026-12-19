//go:build !gortex_indexer_sharded || gortex_indexer_shard2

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

func TestFirstIndexDiskTargetGenerationOwnership(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	handle := store.AtGeneration(42)
	engaged, err := handle.BeginGenerationBulkLoad(42)
	require.NoError(t, err)
	require.True(t, engaged)
	t.Cleanup(func() { require.NoError(t, handle.EndGenerationBulkLoad()) })
	result, err := newFirstIndexBulkIndexer(t, handle, "repo").IndexCtx(t.Context(), firstIndexFixtureRepo(t))
	require.NoError(t, err)
	require.Positive(t, result.NodeCount)
	id, active := store.InGenerationBulkLoad()
	require.True(t, active)
	require.EqualValues(t, 42, id)
	require.Zero(t, store.NodeCount(), "private payload must not write the base generation")
	require.Positive(t, handle.NodeCount())
}

func TestFirstIndexDiskTargetResumeControls(t *testing.T) {
	for _, mode := range []string{"completed high churn", "forced interrupted"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := newFirstIndexStore(t)
			t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "a.go"), "package sample\nfunc A() {}\n")
			mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			entry := config.RepoEntry{Name: "repo", Path: root}
			_, err := mi.TrackRepoCtx(t.Context(), entry)
			require.NoError(t, err)
			prior := store.LoadFileMtimes("repo")
			if mode == "forced interrupted" {
				db, err := sql.Open("sqlite", store.Path())
				require.NoError(t, err)
				_, err = db.Exec("DELETE FROM repo_index_state WHERE repo_prefix='repo'")
				require.NoError(t, err)
				require.NoError(t, db.Close())
				t.Setenv("GORTEX_WARMUP_FULL_RETRACK", "1")
			}
			writeFile(t, filepath.Join(root, "b.go"), "package sample\nfunc B() {}\n")
			restarted := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, restarted.Close(context.Background())) })
			result, err := restarted.ReconcileRepoCtx(t.Context(), entry, prior)
			require.NoError(t, err)
			require.True(t, result.FullRetrack, "completed churn and explicit force retain whole-retrack behavior")
		})
	}
}
