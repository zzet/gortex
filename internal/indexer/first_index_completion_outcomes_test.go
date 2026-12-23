//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

type coldCompletionOutcomeStore struct {
	*store_sqlite.Store
	onPublish func([]string) error
}

func (s *coldCompletionOutcomeStore) SetRepoIndexState(state graph.RepoIndexState) error {
	repos := []string{state.RepoPrefix}
	if s.onPublish != nil {
		if err := s.onPublish(repos); err != nil {
			return err
		}
	}
	return s.Store.SetRepoIndexState(state)
}

// PublishRepoIndexState is the completion's publish on a store that keeps
// work-outstanding records.
func (s *coldCompletionOutcomeStore) PublishRepoIndexState(state graph.RepoIndexState, deferred []string) error {
	if s.onPublish != nil {
		if err := s.onPublish([]string{state.RepoPrefix}); err != nil {
			return err
		}
	}
	return s.Store.PublishRepoIndexState(state, deferred)
}

func TestFirstIndexCompletionReceiptRequiresPublication(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	idx := newFirstIndexBulkIndexer(t, store, "repo")
	for _, pending := range []bool{false, true} {
		idx.coldCompletionPending.Store(pending)
		idx.coldCompletionReady.Store(false)
		outcome := ColdIndexCompletion{RepoPrefix: "repo"}
		ctx := context.WithValue(t.Context(), coldIndexCompletionKey{}, &outcome)
		require.NoError(t, idx.publishColdCompletion(ctx))
		require.False(t, outcome.Completed, "a nil no-op result is not a committed publication")
	}
}

func TestFirstIndexCompletionOutcomes(t *testing.T) {
	// One publish attempt per repository: the publish retries are covered
	// by the work-outstanding tests.
	noRetries := []time.Duration{}
	publishRetryBackoff.Store(&noRetries)
	t.Cleanup(func() { publishRetryBackoff.Store(nil) })
	for _, mode := range []string{"local_failure", "local_deadline", "caller_cancel"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := newFirstIndexStore(t)
			t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			wrapped := &coldCompletionOutcomeStore{Store: store}
			reg := parser.NewRegistry()
			reg.Register(languages.NewPythonExtractor())
			mi := NewMultiIndexer(wrapped, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			mi.BeginParallelBatch()
			for _, name := range []string{"a", "b", "c"} {
				root := t.TempDir()
				writeFile(t, filepath.Join(root, "app.py"), "def value():\n    return 1\n")
				_, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Name: name, Path: root})
				require.NoError(t, err)
			}
			require.NoError(t, mi.RunPreEnrichResolve(t.Context(), map[string]struct{}{"a": {}, "b": {}, "c": {}}, nil))
			mi.RunDeferredPassesAllResult(t.Context())
			require.NoError(t, mi.RunGlobalResolveContext(t.Context()))
			mi.EndBatchContext(t.Context())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			local := errors.New("b publication refused")
			expected := local
			var attempted []string
			wrapped.onPublish = func(repos []string) error {
				require.Len(t, repos, 1)
				attempted = append(attempted, repos[0])
				if repos[0] != "b" {
					return nil
				}
				switch mode {
				case "local_deadline":
					expected = context.DeadlineExceeded
				case "caller_cancel":
					cancel()
					expected = context.Canceled
				}
				return expected
			}
			outcomes, err := mi.CompleteColdIndexesWithResults(ctx)
			require.ErrorIs(t, err, expected)
			require.ErrorContains(t, err, "cold completion for b")
			want := []string{"a", "b", "c"}
			pending := []string{"b"}
			if mode == "caller_cancel" {
				want = []string{"a", "b"}
				pending = []string{"b", "c"}
			} else {
				require.NoError(t, ctx.Err())
			}
			require.Equal(t, want, attempted)
			require.Len(t, outcomes, len(want))
			for i, outcome := range outcomes {
				require.Equal(t, want[i], outcome.RepoPrefix)
				require.Equal(t, outcome.RepoPrefix != "b", outcome.Completed)
				if outcome.RepoPrefix == "b" {
					require.ErrorIs(t, outcome.Err, expected)
				} else {
					require.NoError(t, outcome.Err)
				}
			}
			require.Equal(t, pending, mi.PendingColdIndexes())
			require.False(t, mi.GetIndexer("b").coldCompletionReady.Load())
			for _, name := range []string{"a", "b", "c"} {
				_, found, err := store.GetRepoIndexState(name)
				require.NoError(t, err)
				require.Equal(t, name == "a" || (name == "c" && mode != "caller_cancel"), found)
			}
		})
	}
}
