//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
)

// setOriginHEAD records origin/HEAD -> origin/<branch> in repo, which is how a
// clone remembers the remote's default branch.
func setOriginHEAD(t *testing.T, repo, branch string) {
	t.Helper()
	runGit(t, repo, "update-ref", "refs/remotes/origin/"+branch, "HEAD")
	runGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+branch)
}

// TestFirstAdmissionPrefersTheDefaultBranchCheckout covers a pass that admits
// several checkouts of a family nobody has tracked before, with the feature
// branch listed first in the configuration. The default-branch checkout — by
// origin/HEAD, or by the bare repository's HEAD — takes the primary, whichever
// admission pass runs. A family whose default branch is not known keeps
// configuration order.
func TestFirstAdmissionPrefersTheDefaultBranchCheckout(t *testing.T) {
	type layout struct{ defaultRoot, featureRoot string }
	originLayout := func(name string, recordDefault bool) func(*testing.T, *lifecycleFixture) layout {
		return func(t *testing.T, f *lifecycleFixture) layout {
			main := f.gitRepo(name + "-main")
			if recordDefault {
				setOriginHEAD(t, main, "main")
			}
			return layout{defaultRoot: main, featureRoot: f.worktreeOf(main, name+"-feature")}
		}
	}
	bareLayout := func(t *testing.T, _ *lifecycleFixture) layout {
		git := familyTestGit(t)
		repo, mainWT := bareFamily(t, git)
		feature := filepath.Join(repo, "feature")
		git(repo, "worktree", "add", "-q", feature, "feature")
		return layout{defaultRoot: mainWT, featureRoot: feature}
	}
	bareRootLayout := func(t *testing.T, f *lifecycleFixture) layout {
		roots := bareLayout(t, f)
		_, roots.defaultRoot = gitstate.CheckoutHEADRef(roots.defaultRoot)
		return roots
	}
	seed := func(t *testing.T, f *lifecycleFixture) { require.NoError(t, f.lc.Seed(context.Background())) }
	reload := func(t *testing.T, f *lifecycleFixture) {
		_, err := f.lc.ApplyReload(context.Background())
		require.NoError(t, err)
	}

	for _, tc := range []struct {
		name           string
		build          func(*testing.T, *lifecycleFixture) layout
		admit          func(*testing.T, *lifecycleFixture)
		defaultPrimary bool
	}{
		{name: "boot over origin HEAD", build: originLayout("dfl-boot", true), admit: seed, defaultPrimary: true},
		{name: "reload over origin HEAD", build: originLayout("dfl-reload", true), admit: reload, defaultPrimary: true},
		{name: "boot over bare HEAD", build: bareLayout, admit: seed, defaultPrimary: true},
		{name: "reload over a configured bare repository", build: bareRootLayout, admit: reload, defaultPrimary: true},
		{name: "unknown default keeps configuration order", build: originLayout("dfl-unknown", false), admit: seed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			defer f.close()
			roots := tc.build(t, f)

			gc := f.cm.Global()
			require.NoError(t, gc.AddRepo(config.RepoEntry{Path: roots.featureRoot, Name: "dfl-feature"}))
			require.NoError(t, gc.AddRepo(config.RepoEntry{Path: roots.defaultRoot, Name: "dfl-default"}))
			require.NoError(t, gc.Save())

			tc.admit(t, f)

			defaultGraph, featureGraph := f.familyOf("dfl-default"), f.familyOf("dfl-feature")
			require.Equal(t, defaultGraph.FamilyID, featureGraph.FamilyID, "both checkouts belong to one family")
			assert.Equal(t, tc.defaultPrimary, defaultGraph.IsPrimaryBase,
				"the default-branch checkout's primary role")
			assert.Equal(t, !tc.defaultPrimary, featureGraph.IsPrimaryBase,
				"the feature checkout's primary role")
		})
	}
}

// TestReloadKeepsATrackedCheckoutsName covers a reload that adds the
// default-branch checkout under the name a feature checkout is already tracked
// by. The name, the graph and its rows stay with the tracked checkout. Before
// it is loaded, that takes configuration order: preferring the default branch
// here would index it over the tracked checkout's rows.
func TestReloadKeepsATrackedCheckoutsName(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		loaded, defaultFirst bool
	}{
		{name: "loaded", loaded: true},
		{name: "loaded, default branch configured first", loaded: true, defaultFirst: true},
		{name: "not loaded yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			defer f.close()
			ctx := context.Background()

			main := f.gitRepo("dfl-name-main")
			setOriginHEAD(t, main, "main")
			feature := f.worktreeOf(main, "dfl-name-feature")
			tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: feature, Name: "app"}, TrackSourceCLI)
			require.NoError(t, err)
			require.NoError(t, tracked.CatalogErr)

			entries := []config.RepoEntry{{Path: feature, Name: "app"}, {Path: main, Name: "app"}}
			if tc.defaultFirst {
				slices.Reverse(entries)
			}
			f.cm.Global().ReplaceRepos(entries)
			require.NoError(t, f.cm.Global().Save())
			if !tc.loaded {
				f.restart()
			}
			reloaded, err := f.lc.ApplyReload(ctx)
			require.NoError(t, err)
			collision := &PrefixCollisionError{Prefix: "app", ExistingPath: feature, Path: main, OwnerState: "present"}
			require.Equal(t, []string{collision.Error()}, reloaded.Errors, "the reload reports the entry it could not add")
			assert.Zero(t, reloaded.Removed)

			binding := f.familyOf("app")
			assert.Equal(t, tracked.GraphID, binding.GraphID)
			assert.Equal(t, tracked.CheckoutID, binding.OwnerCheckoutID)
			assert.NotEmpty(t, f.store.GetFileNodes("app/dfl-name-feature.go"), "the tracked checkout keeps its rows")
		})
	}
}

// TestALaterDefaultBranchTrackLeavesThePrimaryAndIsFlagged covers a family
// whose feature branch was tracked first. Tracking the default-branch checkout
// afterwards never takes the primary over on its own; the families overview
// flags the primary as off the default branch until set-primary moves it.
func TestALaterDefaultBranchTrackLeavesThePrimaryAndIsFlagged(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	main := f.gitRepo("dfl-late-main")
	setOriginHEAD(t, main, "main")
	feature := f.worktreeOf(main, "dfl-late-feature")

	first, err := f.lc.Register(ctx, config.RepoEntry{Path: feature, Name: "dfl-late-feature"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, first.CatalogErr)
	later, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "dfl-late-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, later.CatalogErr)
	require.Equal(t, first.FamilyID, later.FamilyID)

	assert.True(t, f.familyOf("dfl-late-feature").IsPrimaryBase, "the first admission keeps the primary")
	assert.False(t, f.familyOf("dfl-late-main").IsPrimaryBase, "a later default-branch track does not take it over")

	family := f.onlyFamilyOverview(first.FamilyID)
	assert.Equal(t, first.GraphID, family.PrimaryGraphID)
	assert.Equal(t, "main", family.DefaultBranch)
	assert.Equal(t, "dfl-late-feature", family.PrimaryBranch)
	assert.True(t, family.PrimaryOffDefaultBranch)
	assert.Zero(t, family.PrimaryEpoch, "the primary was chosen automatically")

	_, err = f.lc.SetPrimary(ctx, later.GraphID)
	require.NoError(t, err)
	moved := f.onlyFamilyOverview(first.FamilyID)
	assert.Equal(t, later.GraphID, moved.PrimaryGraphID)
	assert.Equal(t, "main", moved.PrimaryBranch)
	assert.False(t, moved.PrimaryOffDefaultBranch)
}

// TestAnExplicitPrimaryOffTheDefaultBranchSurvivesReadmission pins that the
// default-branch preference never overrides an explicit set-primary: neither
// re-tracking the default-branch checkout nor a restart's boot pass over both
// configured checkouts moves the primary back.
func TestAnExplicitPrimaryOffTheDefaultBranchSurvivesReadmission(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	main := f.gitRepo("dfl-explicit-main")
	setOriginHEAD(t, main, "main")
	feature := f.worktreeOf(main, "dfl-explicit-feature")

	defaultTracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "dfl-explicit-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, defaultTracked.CatalogErr)
	featureTracked, err := f.lc.Register(ctx, config.RepoEntry{Path: feature, Name: "dfl-explicit-feature"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, featureTracked.CatalogErr)
	require.True(t, f.familyOf("dfl-explicit-main").IsPrimaryBase)

	_, err = f.lc.SetPrimary(ctx, featureTracked.GraphID)
	require.NoError(t, err)

	retracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "dfl-explicit-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, retracked.CatalogErr)
	f.restart()
	require.True(t, f.configLists(main) && f.configLists(feature),
		"the boot pass must see both checkouts, or it proves nothing")
	require.NoError(t, f.lc.Seed(ctx))

	assert.True(t, f.familyOf("dfl-explicit-feature").IsPrimaryBase, "the explicit primary stays")
	assert.False(t, f.familyOf("dfl-explicit-main").IsPrimaryBase)
	family := f.onlyFamilyOverview(featureTracked.FamilyID)
	assert.True(t, family.PrimaryOffDefaultBranch, "the overview still reports the branch")
	assert.Equal(t, int64(1), family.PrimaryEpoch, "the epoch marks the choice as explicit")
}

// onlyFamilyOverview reads one family's overview entry.
func (f *lifecycleFixture) onlyFamilyOverview(familyID string) FamilyOverview {
	f.t.Helper()
	overview, err := f.lc.FamiliesOverview(context.Background(), familyID)
	require.NoError(f.t, err)
	require.Len(f.t, overview.Families, 1)
	return overview.Families[0]
}
