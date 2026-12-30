//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestInitialCopyRestartRetiresPartialGeneration(t *testing.T) {
	runtime, publisher, observation, req := dedicatedRuntimeFixture(t)
	indexGenerationZero(t, &observation.Builder, req)
	ctx := t.Context()
	require.NoError(t, runtime.store.AwaitMaintenanceIdle(ctx))

	// The hook runs before commit. Roll back the fourth step, leaving the
	// preceding pages and the live claim for the next process to discover.
	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	steps := 0
	restore := runtime.store.SetInitialCopyHookForTest(func(context.Context) {
		steps++
		if steps == 4 {
			cancel()
		}
	})
	stopped, err := publisher.ensureInitial(copyCtx, dedicatedRuntimeObserver(runtime, publisher, observation))
	restore()
	require.ErrorIs(t, err, context.Canceled)
	old := stopped.Claim.GenerationID
	require.Positive(t, old)
	require.NoError(t, runtime.store.Close())

	reopened, err := store_sqlite.Open(req.StorePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	catalog := reopened.Catalog()
	publication, found, err := catalog.DedicatedBasePublication(ctx, req.Identity.GraphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "building", publication.AttemptState)
	require.Equal(t, old, publication.Claim.GenerationID)
	row, found, err := catalog.GetViewGeneration(ctx, old)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.ViewGenerationBuilding, row.State)
	partial := reopened.AtGeneration(old)
	require.NotEmpty(t, partial.AllNodes())
	require.NotEmpty(t, partial.AllEdges())
	_, complete, err := partial.GetRepoIndexState(req.RepoPrefix)
	require.NoError(t, err)
	require.False(t, complete)

	// Reinstall the same owner without rotating away the interrupted claim.
	authority := publication.Desire.Authority
	restarted, err := NewDedicatedBaseRuntime(reopened, graphview.NewLeaseManager())
	require.NoError(t, err)
	next, err := restarted.install(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: authority.GraphID, Owner: authority.Owner, Token: authority.Token,
	})
	require.NoError(t, err)
	observation.Builder.Store = reopened
	result, err := next.ensureInitial(ctx, dedicatedRuntimeObserver(restarted.dedicatedBaseRuntime, next, observation))
	require.NoError(t, err)
	ready := result.Adoption.GenerationID
	require.Positive(t, ready)
	require.NotEqual(t, old, ready)
	_, found, err = catalog.GetViewGeneration(ctx, old)
	require.NoError(t, err)
	require.False(t, found)
	require.Empty(t, partial.AllNodes())
	require.Empty(t, partial.AllEdges())
	producers, err := partial.ProducerStates()
	require.NoError(t, err)
	require.Empty(t, producers)

	// Compare the published views, not just row counts. Recovery can reparse
	// the Git tree, which stamps pathless builtins differently from a copy.
	ref, refReq, claim, logs := claimedCopyFixture(t)
	indexGenerationZero(t, ref, refReq)
	fresh := buildClaimedBase(t, ref, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: refReq.RootPath, WorkspaceID: refReq.WorkspaceID, ProjectID: refReq.ProjectID,
	})
	requireClaimedRoutes(t, logs, "copy_generation_zero")
	want := materializeClaimedBase(t, ref, refReq.Identity.GraphID, fresh).Reader
	got := materializeClaimedBase(t, &observation.Builder, req.Identity.GraphID, ready).Reader
	wantNodes, wantEdges := claimedBasePayload(want)
	gotNodes, gotEdges := claimedBasePayload(got)
	require.NotEmpty(t, wantNodes)
	require.NotEmpty(t, wantEdges)
	require.Equal(t, wantEdges, gotEdges)
	if !slices.Equal(wantNodes, gotNodes) {
		assertOnlyBuiltinStampingDiffers(t, want, got)
	}
}
