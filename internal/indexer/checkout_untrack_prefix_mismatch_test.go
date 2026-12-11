package indexer

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// These tests cover a family whose primary graph the catalog binds under one
// repo prefix while the live registry serves the same root under another. The
// coordinator looks the primary up by its catalog prefix, finds nothing, and
// nothing that only waits changes that — so every surface has to name the
// mismatch, and no untrack may start work it cannot finish.

// noYet matches the word a refusal must not use for a condition that does not
// clear on its own.
const noYet = `\byet\b`

// noForget matches guidance that would steer a user to a destructive repair.
const noForget = `(?i)\bforget\b`

// rekeyLiveIndex moves one live repository from the key the catalog bound it
// under to another: the same root and the same indexer, under a registry key
// the catalog does not know. Nothing durable moves.
func rekeyLiveIndex(t *testing.T, mi *MultiIndexer, from, to string) {
	t.Helper()
	mi.mu.Lock()
	defer mi.mu.Unlock()
	meta, idx := mi.repos[from], mi.indexers[from]
	require.NotNil(t, meta, "no live metadata under %s", from)
	require.NotNil(t, idx, "no live indexer under %s", from)
	moved := *meta
	moved.RepoPrefix = to
	delete(mi.repos, from)
	delete(mi.indexers, from)
	mi.repos[to] = &moved
	mi.indexers[to] = idx
}

// unloadLiveIndex takes one live repository out of the registry, the state of
// a daemon that has not loaded it yet. The returned function puts it back so
// teardown closes the indexer.
func unloadLiveIndex(t *testing.T, mi *MultiIndexer, prefix string) func() {
	t.Helper()
	mi.mu.Lock()
	defer mi.mu.Unlock()
	meta, idx := mi.repos[prefix], mi.indexers[prefix]
	require.NotNil(t, idx, "no live indexer under %s", prefix)
	delete(mi.repos, prefix)
	delete(mi.indexers, prefix)
	return func() {
		mi.mu.Lock()
		defer mi.mu.Unlock()
		mi.repos[prefix], mi.indexers[prefix] = meta, idx
	}
}

// registerDedicatedWorktree tracks the family's linked worktree as a
// dedicated checkout of its own, which is what an untrack demotes.
func registerDedicatedWorktree(t *testing.T, f *familyFixture) RegisterResult {
	t.Helper()
	tracked, err := f.lc.Register(t.Context(), config.RepoEntry{Path: f.worktree}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	return tracked
}

// TestPreviewUntrackDemotesWhenPrimaryServed is the guard: a primary the live
// registry serves under its catalog prefix still demotes, with no blockers.
func TestPreviewUntrackDemotesWhenPrimaryServed(t *testing.T) {
	f := newFamilyFixture(t, "served-primary")
	defer f.close()
	registerDedicatedWorktree(t, f)

	preview, err := f.lc.PreviewUntrack(t.Context(), f.worktree)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanDemote, preview.Plan)
	assert.Empty(t, preview.Blockers)
}

func TestPreviewUntrackBlocksOnPrimaryPrefixMismatch(t *testing.T) {
	f := newFamilyFixture(t, "mismatch-preview")
	defer f.close()
	registerDedicatedWorktree(t, f)
	root := f.checkoutOf(f.mainPrefix).RootPath
	const live = "mismatch-preview-live"
	rekeyLiveIndex(t, f.mi, f.mainPrefix, live)

	preview, err := f.lc.PreviewUntrack(t.Context(), f.worktree)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanBlocked, preview.Plan,
		"a primary served under another prefix cannot take the demotion")
	text := strings.Join(preview.Blockers, "\n")
	assert.Contains(t, text, "prefix mismatch")
	assert.Contains(t, text, f.primaryGraph)
	assert.Contains(t, text, f.mainPrefix, "the stale catalog prefix is named")
	assert.Contains(t, text, live, "the live prefix is named")
	assert.Contains(t, text, root, "the root both sides describe is named")
	assert.NotRegexp(t, noYet, text, "waiting does not clear a mismatch")
	assert.NotRegexp(t, noForget, text, "the way forward is never destructive")
}

// TestUntrackMismatchRevokesNothing pins the confirm side: the refusal comes
// before authorization, so no intent is withdrawn and no transition is left
// standing for a demotion that cannot complete.
func TestUntrackMismatchRevokesNothing(t *testing.T) {
	f := newFamilyFixture(t, "mismatch-confirm")
	defer f.close()
	ctx := t.Context()
	tracked := registerDedicatedWorktree(t, f)
	intentsBefore, err := f.catalog.ListTrackingIntents(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(intentsBefore, func(intent store_sqlite.TrackingIntent) bool {
		return intent.Active
	}), "the registration recorded no active intent to protect")
	rekeyLiveIndex(t, f.mi, f.mainPrefix, "mismatch-confirm-live")

	_, err = f.lc.Untrack(ctx, f.worktree)
	require.ErrorIs(t, err, ErrUntrackBlocked)
	assert.Contains(t, err.Error(), "prefix mismatch")
	assert.NotRegexp(t, noYet, err.Error())

	intentsAfter, err := f.catalog.ListTrackingIntents(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	assert.Equal(t, intentsBefore, intentsAfter, "a refused untrack revokes nothing")
	checkout, found, err := f.catalog.GetCheckout(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, store_sqlite.CheckoutModeDedicated, checkout.DesiredMode)
	assert.Equal(t, store_sqlite.CheckoutModeDedicated, checkout.EffectiveMode)
	assert.Empty(t, checkout.ActiveIntentTransitionID)
	_, pending, err := f.catalog.GetIntentTransition(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	assert.False(t, pending, "no demotion transition is recorded")
	_, graphFound, err := f.catalog.GetDedicatedGraph(ctx, tracked.GraphID)
	require.NoError(t, err)
	assert.True(t, graphFound, "the worktree keeps its own graph")
	assert.NotNil(t, f.mi.GetMetadata(tracked.Prefix), "the worktree keeps its live corpus")
}

// TestPreviewUntrackWaitsForUnloadedPrimary covers warm-up: with no live index
// for the primary's root at all, the primary is still loading, and that is
// the one refusal allowed to say "yet". The worktree's own live corpus is
// another root, so it also pins that root identity, not mere presence of a
// live index, is what makes a mismatch.
func TestPreviewUntrackWaitsForUnloadedPrimary(t *testing.T) {
	f := newFamilyFixture(t, "unloaded-primary")
	defer f.close()
	registerDedicatedWorktree(t, f)
	restore := unloadLiveIndex(t, f.mi, f.mainPrefix)
	defer restore()

	preview, err := f.lc.PreviewUntrack(t.Context(), f.worktree)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanBlocked, preview.Plan)
	text := strings.Join(preview.Blockers, "\n")
	assert.Contains(t, text, "primary corpus "+f.mainPrefix+" is not loaded yet")
	assert.Contains(t, text, "retry")
	assert.NotContains(t, text, "prefix mismatch")
}

// TestUntrackMainCheckoutWithStalePrimaryDoesNotEvict pins the side symptom:
// an absolute path to the main checkout resolves to the live prefix, which
// has no catalog identity of its own, so the plan used to be a plain
// eviction — dropping the live corpus and leaving the stale primary behind.
func TestUntrackMainCheckoutWithStalePrimaryDoesNotEvict(t *testing.T) {
	f := newFamilyFixture(t, "mismatch-evict")
	defer f.close()
	ctx := t.Context()
	const live = "mismatch-evict-live"
	rekeyLiveIndex(t, f.mi, f.mainPrefix, live)
	root := f.mi.GetMetadata(live).RootPath

	preview, err := f.lc.PreviewUntrack(ctx, root)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanBlocked, preview.Plan, "the live corpus must not be evicted")
	assert.Empty(t, preview.CheckoutID)
	text := strings.Join(preview.Blockers, "\n")
	assert.Contains(t, text, "prefix mismatch")
	assert.Contains(t, text, f.mainPrefix)
	assert.Contains(t, text, live)
	assert.NotRegexp(t, noForget, text)

	_, err = f.lc.Untrack(ctx, root)
	require.ErrorIs(t, err, ErrUntrackBlocked)

	forget, err := f.lc.PreviewForget(ctx, root)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanBlocked, forget.Plan,
		"forget must not turn the refusal into a removal of the live corpus")
	assert.Empty(t, forget.CheckoutID)

	assert.NotNil(t, f.mi.GetMetadata(live), "the live corpus stays")
	assert.NotNil(t, f.mi.GetIndexer(live), "the live indexer stays")
	primary, found, err := f.catalog.GetDedicatedGraph(ctx, f.primaryGraph)
	require.NoError(t, err)
	require.True(t, found, "the catalog primary stays")
	assert.True(t, primary.IsPrimaryBase)
	assert.Equal(t, f.mainPrefix, primary.RepoPrefix)
}

func TestExplainViewNamesPrefixMismatch(t *testing.T) {
	f := newFamilyFixture(t, "mismatch-explain")
	defer f.close()
	ctx := t.Context()
	// A coordinator over a mismatched primary never builds, so the worktree
	// has no route. Stop the one the fixture woke and withdraw what it routed.
	require.NoError(t, lifecycleCoordinator(t, f.lc, f.automatic.CheckoutID).Close())
	if err := f.catalog.DeleteCheckoutRoute(ctx, f.automatic.CheckoutID); err != nil {
		require.ErrorIs(t, err, store_sqlite.ErrCatalogNotFound)
	}
	const live = "mismatch-explain-live"
	rekeyLiveIndex(t, f.mi, f.mainPrefix, live)

	binding, err := f.lc.ExplainView(ctx, f.worktree)
	require.NoError(t, err)
	assert.False(t, binding.Composed)
	assert.Contains(t, binding.Reason, "prefix mismatch")
	assert.Contains(t, binding.Reason, f.mainPrefix)
	assert.Contains(t, binding.Reason, live)
	assert.NotRegexp(t, noYet, binding.Reason)
	assert.True(t, slices.ContainsFunc(binding.Chain, func(step string) bool {
		return strings.Contains(step, "corpus "+f.mainPrefix+" is not served") && strings.Contains(step, live)
	}), "the chain names the step that cannot be taken: %q", binding.Chain)
}
