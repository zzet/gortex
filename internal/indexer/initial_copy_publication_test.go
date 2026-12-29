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
	"github.com/zzet/gortex/internal/graphview"
)

// A revision sampled before PrePublish is insufficient. Neither unchanged
// Git HEAD nor a byte-identical source after an edit and revert proves that
// the copied rows all came from a single revision.
func TestInitialCopyPublicationRechecksRepository(t *testing.T) {
	for _, scenario := range []string{"unrelated", "source", "revert", "leased", "content"} {
		t.Run(scenario, func(t *testing.T) {
			runtime, publisher, observation, req := dedicatedRuntimeFixture(t)
			core, logs := observer.New(zap.InfoLevel)
			observation.Builder.Logger = zap.New(core)
			indexGenerationZero(t, &observation.Builder, req)
			runtime.leases = graphview.NewLeaseManager()
			s := runtime.store
			state, ok, err := s.GetRepoIndexState(req.RepoPrefix)
			require.NoError(t, err)
			require.True(t, ok)
			require.False(t, state.Dirty)
			id := req.RepoPrefix + "/base.go::Committed"
			before := s.GetNode(id)
			require.NotNil(t, before)
			writeBody := func(body string) error {
				path := req.RepoPrefix + "/base.go"
				return s.ReconcileContentFTSFiles(req.RepoPrefix, []graph.ContentFTSFileReplacement{{
					FilePath: path, Items: []graph.ContentFTSItem{{NodeID: id, FilePath: path, Body: body}},
				}})
			}
			if scenario == "content" {
				require.NoError(t, writeBody("before"))
			}
			var first int64
			observation.PrePublish = func(ctx context.Context, generation int64) error {
				if first != 0 {
					return nil
				}
				first = generation
				if scenario == "unrelated" {
					return s.SetFileMtime("foreign", "other.go", 1)
				}
				if scenario == "content" {
					return writeBody("after")
				}
				if scenario == "leased" {
					t.Cleanup(runtime.leases.Acquire(first).Release)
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
				if scenario == "leased" {
					require.True(t, found)
					require.Equal(t, store_sqlite.ViewGenerationFailed, failed.State)
					require.NotNil(t, s.AtGeneration(first).GetNode(id))
				} else {
					require.False(t, found, "unreferenced failed copy should be retired at replacement")
					require.Empty(t, s.AtGeneration(first).GetRepoNodesLight(req.RepoPrefix))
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

// A reparse may have flushed a late failure key before writing any graph
// rows. Such a key must never be used as the cursor of a new source page.
func TestInitialCopyReplacesSidecarOnlyReservation(t *testing.T) {
	runtime, publisher, observation, req := dedicatedRuntimeFixture(t)
	core, logs := observer.New(zap.InfoLevel)
	observation.Builder.Logger = zap.New(core)
	indexGenerationZero(t, &observation.Builder, req)
	ctx := t.Context()
	catalog := runtime.store.Catalog()
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{Authority: publisher.authority, Identity: observation.Identity})
	require.NoError(t, err)
	interrupted, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{Desire: desire, AttemptToken: "interrupted", ProvenanceCommitOID: observation.ProvenanceCommitOID, CreatedAt: observation.CreatedAt})
	require.NoError(t, err)
	target, err := runtime.store.AtManagedGeneration(interrupted.GenerationID)
	require.NoError(t, err)
	require.NoError(t, target.ReplaceFileIndexFailures(req.RepoPrefix, []graph.FileIndexFailure{{Path: "z.go", Error: "interrupted blob read"}}))
	require.Empty(t, target.AllNodes())
	require.Empty(t, target.AllEdges())
	result, err := publisher.ensureInitial(ctx, dedicatedRuntimeObserver(runtime, publisher, observation))
	require.NoError(t, err)
	requireClaimedRoutes(t, logs, "copy_generation_zero", "reparse_git_tree")
	require.NotEqual(t, interrupted.GenerationID, result.Adoption.GenerationID)
	ready := runtime.store.AtGeneration(result.Adoption.GenerationID)
	require.NotNil(t, ready.GetNode(req.RepoPrefix+"/base.go::Committed"))
	failures, err := ready.FileIndexFailuresForRepo(req.RepoPrefix)
	require.NoError(t, err)
	require.Empty(t, failures)
	_, found, err := catalog.GetViewGeneration(ctx, interrupted.GenerationID)
	require.NoError(t, err)
	require.False(t, found)
}
