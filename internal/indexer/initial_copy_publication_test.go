//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A revision sampled before PrePublish is insufficient. Neither unchanged
// Git HEAD nor a byte-identical source after an edit and revert proves that
// the copied rows all came from a single revision.
func TestInitialCopyPublicationRechecksRepository(t *testing.T) {
	for _, scenario := range []string{"unrelated", "source", "revert"} {
		t.Run(scenario, func(t *testing.T) {
			runtime, publisher, observation, req := dedicatedRuntimeFixture(t)
			core, logs := observer.New(zap.InfoLevel)
			observation.Builder.Logger = zap.New(core)
			indexGenerationZero(t, &observation.Builder, req)
			s := runtime.store
			state, ok, err := s.GetRepoIndexState(req.RepoPrefix)
			require.NoError(t, err)
			require.True(t, ok)
			require.False(t, state.Dirty)
			id := req.RepoPrefix + "/base.go::Committed"
			before := s.GetNode(id)
			require.NotNil(t, before)
			var first int64
			observation.PrePublish = func(ctx context.Context, generation int64) error {
				if first != 0 {
					return nil
				}
				first = generation
				if scenario == "unrelated" {
					return s.SetFileMtime("foreign", "other.go", 1)
				}
				replacement := *before
				replacement.Name = "ChangedDuringCopy"
				if err := s.AddBatchChecked([]*graph.Node{&replacement}, nil); err != nil {
					return err
				}
				if scenario == "revert" {
					return s.AddBatchChecked([]*graph.Node{before}, nil)
				}
				return nil
			}
			result, err := publisher.ensureInitial(t.Context(), dedicatedRuntimeObserver(runtime, publisher, observation))
			require.NoError(t, err)
			require.Positive(t, first)
			ready := result.Adoption.GenerationID
			require.Positive(t, ready)
			if scenario == "unrelated" {
				require.Equal(t, first, ready)
				requireClaimedRoutes(t, logs, "copy_generation_zero")
			} else {
				require.NotEqual(t, first, ready)
				requireClaimedRoutes(t, logs, "copy_generation_zero", "reparse_git_tree")
				failed, found, err := s.Catalog().GetViewGeneration(t.Context(), first)
				require.NoError(t, err)
				if found {
					require.Equal(t, store_sqlite.ViewGenerationFailed, failed.State)
				}
			}
			node := s.AtGeneration(ready).GetNode(id)
			require.NotNil(t, node)
			require.Equal(t, before.Name, node.Name)
			rec, found, err := s.Catalog().GetDedicatedGraph(t.Context(), req.Identity.GraphID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, ready, rec.ActiveGenerationID)
		})
	}
}
