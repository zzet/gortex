//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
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

// TestPreviewForgetTargetsNestedAutomaticWorktreeWithoutRetiringPrimary
// reproduces the primary-closure data-loss bug: a linked worktree stored under
// `<primary>/.worktrees/<name>` shares a lexical path prefix with its primary
// repository. Explicit forget (while still on disk or during removal_grace)
// must target only that automatic checkout, never resolve up to the primary
// prefix, and fail closed once the worktree row itself is gone.
func TestPreviewForgetTargetsNestedAutomaticWorktreeWithoutRetiringPrimary(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()

	main := f.gitRepo("nested-primary")
	nestedReady := filepath.Join(main, ".worktrees", "nested-ready")
	nestedRemoved := filepath.Join(main, ".worktrees", "nested-removed")
	runGit(t, main, "worktree", "add", "-q", "-b", "nested-ready", nestedReady)
	runGit(t, main, "worktree", "add", "-q", "-b", "nested-removed", nestedRemoved)

	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "nested-primary"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)

	_, err = f.lc.Sweep(ctx)
	require.NoError(t, err)

	checkouts, err := f.catalog.ListCheckouts(ctx, tracked.FamilyID)
	require.NoError(t, err)
	byRoot := map[string]store_sqlite.Checkout{}
	for _, co := range checkouts {
		byRoot[pathkey.IdentityKey(pathkey.CanonicalPath(co.RootPath))] = co
	}
	readyCO, ok := byRoot[pathkey.IdentityKey(pathkey.CanonicalPath(nestedReady))]
	require.True(t, ok, "nested-ready checkout must be registered")
	removedCO, ok := byRoot[pathkey.IdentityKey(pathkey.CanonicalPath(nestedRemoved))]
	require.True(t, ok, "nested-removed checkout must be registered")
	f.activateAndWait(readyCO.CheckoutID)
	f.activateAndWait(removedCO.CheckoutID)

	// Remove one nested worktree via git and reconcile so it enters removal_grace.
	runGit(t, main, "worktree", "remove", "--force", nestedRemoved)
	_, err = f.lc.ReconcileFamily(ctx, tracked.FamilyID)
	require.NoError(t, err)

	// PreviewUntrack must report already_automatic without touching the primary.
	untrackRemovedPreview, err := f.lc.PreviewUntrack(ctx, nestedRemoved)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanAlreadyAutomatic, untrackRemovedPreview.Plan)
	assert.Equal(t, removedCO.CheckoutID, untrackRemovedPreview.CheckoutID)
	assert.False(t, untrackRemovedPreview.IsPrimary)

	// PreviewForget + ApplyUntrack on the removed nested worktree must forget
	// only removedCO, leaving main, nestedReady, and config.yaml intact.
	forgetRemoved, err := f.lc.PreviewForget(ctx, nestedRemoved)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanForget, forgetRemoved.Plan)
	assert.Equal(t, removedCO.CheckoutID, forgetRemoved.CheckoutID)
	assert.False(t, forgetRemoved.IsPrimary)
	assert.Empty(t, forgetRemoved.GraphID)
	assert.Empty(t, forgetRemoved.Prefix)

	resRemoved, err := f.lc.ApplyUntrack(ctx, forgetRemoved)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanForget, resRemoved.Plan)
	assert.Equal(t, removedCO.CheckoutID, resRemoved.CheckoutID)
	assert.False(t, resRemoved.Pending)

	_, stillRemoved, err := f.catalog.GetCheckout(ctx, removedCO.CheckoutID)
	require.NoError(t, err)
	assert.False(t, stillRemoved, "forgotten worktree row must be removed")

	// Retrying forget/untrack after the worktree row is gone must never climb to
	// the parent primary repository.
	_, err = f.lc.PreviewForget(ctx, nestedRemoved)
	require.ErrorIs(t, err, ErrCheckoutTargetNotRoot)
	assert.False(t, errors.Is(err, ErrCheckoutNotTracked))
	_, err = f.lc.PreviewUntrack(ctx, nestedRemoved)
	require.ErrorIs(t, err, ErrCheckoutTargetNotRoot)
	assert.False(t, errors.Is(err, ErrCheckoutNotTracked))

	// Hold an unrelated pending repository cleanup state to verify forgetting
	// an automatic checkout (`preview.Prefix == ""`) does not match every
	// pending cleanup via empty-prefix wildcard finalization.
	runtime, err := f.lc.repositoryCleanupRuntime()
	require.NoError(t, err)
	runtime.mu.Lock()
	runtime.states["unrelated-graph"] = &repositoryCleanupState{
		graphID:     "unrelated-graph",
		identity:    store_sqlite.RepositoryCleanupIdentity{GraphID: "unrelated-graph", RepoPrefix: "unrelated"},
		attemptDone: make(chan struct{}),
	}
	runtime.mu.Unlock()
	t.Cleanup(func() {
		runtime.mu.Lock()
		delete(runtime.states, "unrelated-graph")
		runtime.mu.Unlock()
	})

	// PreviewForget + ApplyUntrack on a still-accessible automatic worktree
	// also forgets only that worktree.
	forgetReady, err := f.lc.PreviewForget(ctx, nestedReady)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanForget, forgetReady.Plan)
	assert.Equal(t, readyCO.CheckoutID, forgetReady.CheckoutID)
	assert.False(t, forgetReady.IsPrimary)
	assert.True(t, forgetReady.Accessible)

	resReady, err := f.lc.ApplyUntrack(ctx, forgetReady)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanForget, resReady.Plan)
	assert.Equal(t, readyCO.CheckoutID, resReady.CheckoutID)
	assert.False(t, resReady.Pending, "unrelated held cleanup must not block automatic checkout forget")

	_, stillReady, err := f.catalog.GetCheckout(ctx, readyCO.CheckoutID)
	require.NoError(t, err)
	assert.False(t, stillReady)

	// The primary checkout, graph, live metadata, and config entry must survive.
	mainCO, found, err := f.catalog.GetCheckout(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, store_sqlite.CheckoutStateReady, mainCO.State)
	primaryGraph, found, err := f.catalog.GetDedicatedGraph(ctx, tracked.GraphID)
	require.NoError(t, err)
	assert.True(t, found)
	assert.True(t, primaryGraph.IsPrimaryBase)
	assert.NotNil(t, f.mi.GetMetadata(tracked.Prefix))
	assert.True(t, f.configLists(main))
}

func TestPreviewForgetTargetsExternalAutomaticWorktree(t *testing.T) {
	f := newFamilyFixture(t, "ext-forget")
	defer f.close()
	ctx := t.Context()

	forget, err := f.lc.PreviewForget(ctx, f.worktree)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanForget, forget.Plan)
	assert.Equal(t, f.automatic.CheckoutID, forget.CheckoutID)
	assert.False(t, forget.IsPrimary)

	result, err := f.lc.ApplyUntrack(ctx, forget)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanForget, result.Plan)
	assert.Equal(t, f.automatic.CheckoutID, result.CheckoutID)

	_, found, err := f.catalog.GetCheckout(ctx, f.automatic.CheckoutID)
	require.NoError(t, err)
	assert.False(t, found)
	assert.NotNil(t, f.mi.GetMetadata(f.mainPrefix))
	assert.True(t, f.configLists(f.main))
}

func TestPreviewUntrackAndForgetRespectGitBoundaries(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()

	main := f.gitRepo("boundary-main")
	nestedGit := filepath.Join(main, "vendored-theme")
	nestedSub := filepath.Join(nestedGit, "sub", "deep")
	nestedFile := filepath.Join(nestedSub, "leaf.go")
	require.NoError(t, os.MkdirAll(filepath.Join(nestedGit, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(nestedSub, 0o755))
	require.NoError(t, os.WriteFile(nestedFile, []byte("package deep\n"), 0o644))

	// A `.git` file (submodule / unregistered worktree marker) must also block climbing.
	gitfileRepo := filepath.Join(main, "submodule-repo")
	gitfileSub := filepath.Join(gitfileRepo, "pkg")
	require.NoError(t, os.MkdirAll(gitfileSub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitfileRepo, ".git"), []byte("gitdir: ../.git/modules/sub\n"), 0o644))

	subDir := filepath.Join(main, "pkg", "sub")
	require.NoError(t, os.MkdirAll(subDir, 0o755))

	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "boundary-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)

	for _, blocked := range []string{nestedGit, nestedSub, nestedFile, gitfileRepo, gitfileSub} {
		_, err = f.lc.PreviewUntrack(ctx, blocked)
		require.Errorf(t, err, "PreviewUntrack(%s) must reject separate git boundary", blocked)
		require.ErrorIs(t, err, ErrCheckoutTargetNotRoot)
		assert.False(t, errors.Is(err, ErrCheckoutNotTracked))
		_, err = f.lc.PreviewForget(ctx, blocked)
		require.Errorf(t, err, "PreviewForget(%s) must reject separate git boundary", blocked)
		require.ErrorIs(t, err, ErrCheckoutTargetNotRoot)
		assert.False(t, errors.Is(err, ErrCheckoutNotTracked))
	}

	// Symlinks escaping main or pointing into nested `.git` repos must fail closed.
	outside := t.TempDir()
	extLink := filepath.Join(main, "ext-link")
	nestedDirLink := filepath.Join(main, "nested-dir-link")
	nestedFileLink := filepath.Join(main, "nested-file-link.go")
	if os.Symlink(outside, extLink) == nil &&
		os.Symlink(nestedSub, nestedDirLink) == nil &&
		os.Symlink(nestedFile, nestedFileLink) == nil {
		for _, link := range []string{extLink, nestedDirLink, nestedFileLink} {
			_, err = f.lc.PreviewUntrack(ctx, link)
			require.Errorf(t, err, "PreviewUntrack(%s) must reject symlink across boundary", link)
			require.ErrorIs(t, err, ErrCheckoutTargetNotRoot)
			assert.False(t, errors.Is(err, ErrCheckoutNotTracked))
		}
	}

	// An ordinary subdirectory does not stand for the repository around it,
	// for untrack or forget. The refusal names that repository.
	for _, preview := range []func(context.Context, string) (UntrackPreview, error){f.lc.PreviewUntrack, f.lc.PreviewForget} {
		_, err = preview(ctx, subDir)
		require.ErrorIs(t, err, ErrCheckoutTargetNotRoot)
		assert.ErrorContains(t, err, "is inside ")
		assert.ErrorContains(t, err, filepath.Base(main))
		assert.False(t, errors.Is(err, ErrCheckoutNotTracked))
	}

	assert.False(t, matchesCheckoutRoot("", ""))
	assert.False(t, matchesCheckoutRoot(main, ""))
}

func TestPreviewTargetsDeeperUncatalogedLiveRepoOverCatalogedAncestor(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()

	main := f.gitRepo("parent-cat")
	trackedMain, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "parent-cat"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, trackedMain.CatalogErr)

	// Plain non-git directory inside main tracked directly in MultiIndexer
	// without a catalog checkout row.
	liveNested := filepath.Join(main, "notes-live")
	require.NoError(t, os.MkdirAll(liveNested, 0o755))
	writeFile(t, filepath.Join(liveNested, "main.go"), "package notes\n")
	_, err = f.mi.TrackRepo(config.RepoEntry{Path: liveNested, Name: "notes-live"})
	require.NoError(t, err)

	untrackPreview, err := f.lc.PreviewUntrack(ctx, liveNested)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanEvict, untrackPreview.Plan)
	assert.Equal(t, "notes-live", untrackPreview.Prefix)
	assert.Empty(t, untrackPreview.CheckoutID)

	forgetPreview, err := f.lc.PreviewForget(ctx, liveNested)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanEvict, forgetPreview.Plan)
	assert.Equal(t, "notes-live", forgetPreview.Prefix)
	assert.Empty(t, forgetPreview.CheckoutID)

	// Passing the bare prefix for an uncataloged live repo (no checkout row)
	// must continue to resolve to that prefix.
	untrackByPrefix, err := f.lc.PreviewUntrack(ctx, "notes-live")
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanEvict, untrackByPrefix.Plan)
	assert.Equal(t, "notes-live", untrackByPrefix.Prefix)
	assert.Empty(t, untrackByPrefix.CheckoutID)

	forgetByPrefix, err := f.lc.PreviewForget(ctx, "notes-live")
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanEvict, forgetByPrefix.Plan)
	assert.Equal(t, "notes-live", forgetByPrefix.Prefix)
	assert.Empty(t, forgetByPrefix.CheckoutID)
}

func TestPreviewUntrackUnmountedSymlinkAliasResolvesCatalogCheckout(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()

	realRoot := f.gitRepo("real-alias-repo")
	linkDir := t.TempDir()
	aliasRoot := filepath.Join(linkDir, "repo-link")
	if err := os.Symlink(realRoot, aliasRoot); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: aliasRoot, Name: "alias-repo"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)

	// Remove the symlink so checkoutForPath("/.../repo-link") misses the
	// canonical Git RootPath while MultiIndexer still holds aliasRoot.
	require.NoError(t, os.Remove(aliasRoot))

	preview, err := f.lc.PreviewUntrack(ctx, aliasRoot)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanPrimaryClosure, preview.Plan)
	assert.Equal(t, tracked.CheckoutID, preview.CheckoutID)
	assert.Equal(t, "alias-repo", preview.Prefix)
}

func TestPreviewAndApplyUntrackUnboundDedicatedCheckoutEvictsLiveMetadata(t *testing.T) {
	f := newFamilyFixture(t, "unbound-dedicated")
	defer f.close()
	ctx := t.Context()

	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: f.worktree}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	require.NotNil(t, f.mi.GetMetadata(tracked.Prefix))
	require.True(t, f.configLists(f.worktree))

	require.NoError(t, f.catalog.DeleteDedicatedGraph(ctx, tracked.GraphID))

	// A dedicated checkout whose catalog row outlives its DedicatedGraph row
	// (e.g. failed bindDedicatedGraph or mid-demotion) must still resolve its
	// live root prefix so PreviewUntrack keeps its prefix and PreviewForget +
	// ApplyUntrack evicts MultiIndexer metadata and config.yaml.
	untrackPreview, err := f.lc.PreviewUntrack(ctx, f.worktree)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanDemote, untrackPreview.Plan)
	assert.Equal(t, tracked.CheckoutID, untrackPreview.CheckoutID)
	assert.Equal(t, tracked.Prefix, untrackPreview.Prefix)

	forgetPreview, err := f.lc.PreviewForget(ctx, f.worktree)
	require.NoError(t, err)
	assert.Equal(t, UntrackPlanForget, forgetPreview.Plan)
	assert.Equal(t, tracked.CheckoutID, forgetPreview.CheckoutID)
	assert.Equal(t, tracked.Prefix, forgetPreview.Prefix)

	res, err := f.lc.ApplyUntrack(ctx, forgetPreview)
	require.NoError(t, err)
	assert.Equal(t, tracked.Prefix, res.Prefix)
	assert.False(t, res.Pending)
	_, found, err := f.catalog.GetCheckout(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, f.mi.GetMetadata(tracked.Prefix), "live metadata must be evicted even without a DedicatedGraph row")
	assert.False(t, f.configLists(f.worktree), "config entry must be removed")
}

func TestPreviewFailsClosedOnLiveAndCatalogPrefixMismatch(t *testing.T) {
	t.Run("renamed live prefix at same root", func(t *testing.T) {
		f := newLifecycleFixture(t)
		defer f.close()
		ctx := t.Context()

		root := f.gitRepo("renamed-repo")
		tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "old-name"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, tracked.CatalogErr)

		// Simulate a rename where the repo is now loaded live under "new-name"
		// while the catalog DedicatedGraph still holds "old-name".
		f.mi.UntrackRepo("old-name")
		_, err = f.mi.TrackRepo(config.RepoEntry{Path: root, Name: "new-name"})
		require.NoError(t, err)

		_, err = f.lc.PreviewUntrack(ctx, root)
		require.ErrorIs(t, err, ErrUntrackBlocked)
		_, err = f.lc.PreviewForget(ctx, root)
		require.ErrorIs(t, err, ErrUntrackBlocked)
		assert.NotNil(t, f.mi.GetMetadata("new-name"))
	})

	t.Run("old catalog prefix reused live by another repo", func(t *testing.T) {
		f := newLifecycleFixture(t)
		defer f.close()
		ctx := t.Context()

		rootA := f.gitRepo("repo-a")
		trackedA, err := f.lc.Register(ctx, config.RepoEntry{Path: rootA, Name: "shared-prefix"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, trackedA.CatalogErr)

		// Unload rootA from MultiIndexer and load an unrelated repo under the
		// old prefix; resolving rootA must refuse instead of targeting rootB.
		f.mi.UntrackRepo("shared-prefix")
		rootB := f.gitRepo("repo-b")
		_, err = f.mi.TrackRepo(config.RepoEntry{Path: rootB, Name: "shared-prefix"})
		require.NoError(t, err)

		_, err = f.lc.PreviewUntrack(ctx, rootA)
		require.ErrorIs(t, err, ErrUntrackBlocked)
		_, err = f.lc.PreviewForget(ctx, rootA)
		require.ErrorIs(t, err, ErrUntrackBlocked)
		_, err = f.lc.PreviewUntrack(ctx, "shared-prefix")
		require.ErrorIs(t, err, ErrUntrackBlocked)
		_, err = f.lc.PreviewForget(ctx, "shared-prefix")
		require.ErrorIs(t, err, ErrUntrackBlocked)
		metaB := f.mi.GetMetadata("shared-prefix")
		require.NotNil(t, metaB)
		assert.True(t, matchesCheckoutRoot(metaB.RootPath, rootB))
	})

	t.Run("two catalog rows at one root", func(t *testing.T) {
		f := newLifecycleFixture(t)
		defer f.close()
		ctx := t.Context()

		root := f.gitRepo("dup-root")
		tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "dup-root"}, TrackSourceCLI)
		require.NoError(t, err)
		require.NoError(t, tracked.CatalogErr)

		// Insert an earlier-ordered stale family/checkout row pointing at the
		// same root so checkoutForPath picks it first while tracked owns the
		// live prefix.
		require.NoError(t, f.catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
			FamilyID:          "000-stale-family",
			CommonDirIdentity: filepath.Join(t.TempDir(), ".git"),
			State:             "family_ready",
		}))
		require.NoError(t, f.catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
			CheckoutID:    "000-stale-checkout",
			Incarnation:   "inc-stale",
			FamilyID:      "000-stale-family",
			RootPath:      pathkey.CanonicalPath(root),
			AdminName:     "main",
			State:         store_sqlite.CheckoutStateReady,
			DesiredMode:   store_sqlite.CheckoutModeAutomatic,
			EffectiveMode: store_sqlite.CheckoutModeAutomatic,
		}))

		_, err = f.lc.PreviewUntrack(ctx, root)
		require.ErrorIs(t, err, ErrUntrackBlocked)
		_, err = f.lc.PreviewForget(ctx, root)
		require.ErrorIs(t, err, ErrUntrackBlocked)
	})
}

func TestPreviewFailsClosedWhenLiveRepoEvictedBetweenResolveAndMetadata(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()

	main := f.gitRepo("evict-race-main")
	trackedMain, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "evict-race-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, trackedMain.CatalogErr)

	liveNested := filepath.Join(main, "notes")
	require.NoError(t, os.MkdirAll(liveNested, 0o755))
	writeFile(t, filepath.Join(liveNested, "main.go"), "package notes\n")
	_, err = f.mi.TrackRepo(config.RepoEntry{Path: liveNested, Name: "notes-live"})
	require.NoError(t, err)

	prevHook := resolveDestructiveAfterLivePrefixHook
	resolveDestructiveAfterLivePrefixHook = func(prefix string) {
		if prefix == "notes-live" {
			f.mi.UntrackRepo("notes-live")
		}
	}
	t.Cleanup(func() {
		resolveDestructiveAfterLivePrefixHook = prevHook
	})

	// Evicting notes-live between ResolvePrefix and GetMetadata must fail
	// closed instead of falling through to the enclosing primary catalog row.
	_, err = f.lc.PreviewUntrack(ctx, liveNested)
	require.ErrorIs(t, err, ErrCheckoutNotTracked)
	assert.NotNil(t, f.mi.GetMetadata(trackedMain.Prefix))
}

func TestPreviewRefusesDedicatedCheckoutWithoutGraphOrLiveMetadata(t *testing.T) {
	f := newFamilyFixture(t, "unloaded-dedicated")
	defer f.close()
	ctx := t.Context()

	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: f.worktree}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	require.True(t, f.configLists(f.worktree))

	// Remove both the DedicatedGraph row and live metadata while keeping the
	// dedicated catalog checkout row and config entry (e.g. a configured root
	// that never loaded).
	require.NoError(t, f.catalog.DeleteDedicatedGraph(ctx, tracked.GraphID))
	f.mi.UntrackRepo(tracked.Prefix)
	require.NoError(t, f.cm.Global().AddRepo(config.RepoEntry{Path: f.worktree}))
	require.NoError(t, f.cm.Global().Save())
	require.Nil(t, f.mi.GetMetadata(tracked.Prefix))
	require.True(t, f.configLists(f.worktree))

	_, err = f.lc.PreviewUntrack(ctx, f.worktree)
	require.ErrorIs(t, err, ErrCheckoutNotTracked)
	_, err = f.lc.PreviewForget(ctx, f.worktree)
	require.ErrorIs(t, err, ErrCheckoutNotTracked)
	assert.True(t, f.configLists(f.worktree))
}

func TestApplyUntrackEmptyPrefixStaleGuardUsesCheckoutRoot(t *testing.T) {
	f := newFamilyFixture(t, "empty-prefix-label")
	defer f.close()
	ctx := t.Context()

	preview, err := f.lc.PreviewForget(ctx, f.worktree)
	require.NoError(t, err)
	require.Empty(t, preview.Prefix)
	require.NotEmpty(t, preview.Incarnation)

	preview.Incarnation = "stale-incarnation"
	_, err = f.lc.ApplyUntrack(ctx, preview)
	require.ErrorIs(t, err, store_sqlite.ErrCatalogStaleGuard)
	assert.Contains(t, err.Error(), f.automatic.RootPath)
}
