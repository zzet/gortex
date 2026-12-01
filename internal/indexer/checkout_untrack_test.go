package indexer

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// TestPreviewUntrackRejectsUnknownRelativeSelectorFromTrackedRoot reproduces
// the daemon-CWD hazard: the generic resolver considers every relative token a
// descendant of the daemon's current repository. Destructive resolution must
// fail closed instead of turning a typo into that repository's prefix.
func TestPreviewUntrackRejectsUnknownRelativeSelectorFromTrackedRoot(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()
	root := f.gitRepo("selector-main")
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "selector-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)

	oldCWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(root))
	defer func() { require.NoError(t, os.Chdir(oldCWD)) }()

	preview, err := f.lc.PreviewUntrack(ctx, "definitely-not-a-repository")
	require.ErrorIs(t, err, ErrCheckoutNotTracked)
	assert.Empty(t, preview.Prefix)
	assert.NotNil(t, f.mi.GetMetadata(tracked.Prefix), "a rejected selector must not move live state")
	_, found, graphErr := f.catalog.GetDedicatedGraph(ctx, GraphIDFor(tracked.Prefix))
	require.NoError(t, graphErr)
	assert.True(t, found, "a rejected selector must not move catalog state")

	valid, err := f.lc.PreviewUntrack(ctx, tracked.Prefix)
	require.NoError(t, err)
	assert.Equal(t, tracked.Prefix, valid.Prefix, "an exact prefix remains a valid destructive selector")
}

// TestApplyUntrackCancellationBeforeValidationWritesNothing pins the other
// side of the cancellation boundary: detachment starts only after the catalog
// guards have passed, so a request already cancelled at confirm time cannot
// revoke intents or start cleanup.
func TestApplyUntrackCancellationBeforeValidationWritesNothing(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()
	root := f.gitRepo("cancelled-untrack")
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "cancelled-untrack"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	preview, err := f.lc.PreviewUntrack(ctx, tracked.Prefix)
	require.NoError(t, err)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = f.lc.ApplyUntrack(cancelled, preview)
	require.Error(t, err)
	assert.NotNil(t, f.mi.GetMetadata(tracked.Prefix))
	intents, listErr := f.catalog.ListTrackingIntents(ctx, tracked.CheckoutID)
	require.NoError(t, listErr)
	require.Len(t, intents, 1)
	assert.True(t, intents[0].Active, "validation cancellation must precede intent revocation")
}

// TestPreviewUntrackResolvesDurableIdentityWithoutLiveMetadata protects cleanup
// of a stale daemon state: an exact catalog prefix and an absolute checkout
// path still address the intended checkout even after its in-memory corpus
// entry is gone.
func TestPreviewUntrackResolvesDurableIdentityWithoutLiveMetadata(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()
	root := f.gitRepo("selector-stale")
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "selector-stale"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	checkout := f.checkoutOf(tracked.Prefix)

	f.mi.UntrackRepo(tracked.Prefix)
	require.Nil(t, f.mi.GetMetadata(tracked.Prefix))

	byPrefix, err := f.lc.PreviewUntrack(ctx, tracked.Prefix)
	require.NoError(t, err)
	assert.Equal(t, checkout.CheckoutID, byPrefix.CheckoutID)
	assert.Equal(t, tracked.Prefix, byPrefix.Prefix)

	byPath, err := f.lc.PreviewUntrack(ctx, root)
	require.NoError(t, err)
	assert.Equal(t, checkout.CheckoutID, byPath.CheckoutID)
	assert.Equal(t, tracked.Prefix, byPath.Prefix)
}

// Model the catalog after a demotion has published automatic mode but the
// former dedicated binding is still standing. A second untrack must not
// attempt to authorize another demotion or retire that binding itself.
func TestUntrackAlreadyAutomaticWithRetainedBinding(t *testing.T) {
	f := newFamilyFixture(t, "already-automatic")
	defer f.close()
	ctx := t.Context()
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: f.worktree}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	before, err := f.lc.PreviewUntrack(ctx, f.worktree)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanDemote, before.Plan)
	_, blocked, err := f.catalog.RevokeTrackingIntents(ctx, tracked.CheckoutID, 1, []store_sqlite.IntentSourceKind{store_sqlite.IntentSourceCLITrack})
	require.NoError(t, err)
	require.Empty(t, blocked)
	require.NoError(t, f.catalog.UpdateCheckoutState(ctx, store_sqlite.UpdateCheckoutStateRequest{
		CheckoutID: tracked.CheckoutID, Incarnation: before.Incarnation,
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}))

	require.NoError(t, f.catalog.UpsertTrackingIntent(ctx, store_sqlite.TrackingIntent{
		IntentID: "intent-after-demotion", CheckoutID: tracked.CheckoutID,
		SourceKind: store_sqlite.IntentSourceProjectMembership, SourceLocator: "project:test",
		Active: true, CreatedAt: 2,
	}))

	for _, apply := range []func() (UntrackResult, error){
		func() (UntrackResult, error) { return f.lc.Untrack(ctx, f.worktree) },
		func() (UntrackResult, error) { return f.lc.Untrack(ctx, tracked.Prefix) },
		func() (UntrackResult, error) { return f.lc.ApplyUntrack(ctx, before) },
	} {
		result, err := apply()
		require.NoError(t, err)
		require.Equal(t, UntrackPlanAlreadyAutomatic, result.Plan)
		require.Equal(t, tracked.CheckoutID, result.CheckoutID)
		require.Zero(t, result.NodesRemoved)
		require.Zero(t, result.EdgesRemoved)
		require.Empty(t, result.Revoked)
	}
	_, found, err := f.catalog.GetDedicatedGraph(ctx, tracked.GraphID)
	require.NoError(t, err)
	require.True(t, found, "a no-op must not purge a retained binding")
	require.NotNil(t, f.mi.GetMetadata(tracked.Prefix))
	require.True(t, f.configLists(f.worktree), "the no-op must not rewrite configuration")
	intents, err := f.catalog.ListTrackingIntents(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(intents, func(intent store_sqlite.TrackingIntent) bool {
		return intent.IntentID == "intent-after-demotion" && intent.Active
	}), "the no-op must preserve a newer tracking intent")
	forget, err := f.lc.PreviewForget(ctx, tracked.Prefix)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanForget, forget.Plan, "explicit forget still previews removal")

	automatic, err := f.lc.PreviewUntrack(ctx, tracked.Prefix)
	require.NoError(t, err)
	require.NoError(t, f.catalog.UpdateCheckoutState(ctx, store_sqlite.UpdateCheckoutStateRequest{
		CheckoutID: tracked.CheckoutID, Incarnation: before.Incarnation,
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}))
	_, err = f.lc.ApplyUntrack(ctx, automatic)
	require.ErrorIs(t, err, store_sqlite.ErrCatalogStaleGuard, "a no-op preview must not apply after promotion")
}
