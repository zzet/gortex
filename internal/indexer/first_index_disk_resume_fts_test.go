//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

type diskResumeFTSCancel struct{ cancel context.CancelFunc }

func (r diskResumeFTSCancel) Report(stage string, _, _ int) {
	if stage == "building symbol fts" {
		r.cancel()
	}
}

func TestFirstIndexDiskTargetResumeFTSFailure(t *testing.T) {
	for _, mode := range []string{"error", "cancel"} {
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
			// Reproduce the killed store's graph+mtime/no-success/no-FTS boundary.
			db, err := sql.Open("sqlite", store.Path())
			require.NoError(t, err)
			_, err = db.Exec("DELETE FROM repo_index_state WHERE repo_prefix='repo'")
			require.NoError(t, err)
			require.NoError(t, db.Close())
			require.NoError(t, store.ResetSymbolFTS("repo"))
			writeFile(t, filepath.Join(root, "b.go"), "package sample\nfunc B() {}\n")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "error" {
				firstIndexDrainFTSTrigger(t, store)
			} else {
				ctx = progress.WithReporter(ctx, diskResumeFTSCancel{cancel})
			}
			restarted := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, restarted.Close(context.Background())) })
			_, err = restarted.ReconcileRepoCtx(ctx, entry, prior)
			require.Error(t, err)
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorContains(t, err, "injected drain FTS error")
			}
			_, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			require.False(t, found)
			require.Equal(t, prior, store.LoadFileMtimes("repo"), "failure must precede parsing/publishing missing files")
		})
	}
}
