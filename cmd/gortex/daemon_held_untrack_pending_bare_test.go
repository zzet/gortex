package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/testutil/bareowner"
)

func TestWarmupRetainsLoadRecordForPendingBareOwner(t *testing.T) {
	ctx := t.Context()
	base := startupPublicationEnv(t)
	source := startupPublicationRepo(t, base, "source")
	bare := filepath.Join(base, "pending.git")
	git := initTestGit(t)
	git("", "clone", "-q", "--bare", "--", source, bare)
	bare = pathkey.CanonicalExistingRoot(bare)

	state, err := buildDaemonState(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() {
		state.basePublisher.Close()
		state.lifecycle.Close()
		require.NoError(t, state.shared.Close())
	})

	const prefix = "pending"
	require.NoError(t, state.configManager.Global().AddRepo(config.RepoEntry{Path: bare, Name: prefix}))
	require.NoError(t, state.configManager.Global().Save())
	store := state.graph.(*store_sqlite.Store)
	catalog := store.Catalog()
	familyID, graphID := indexer.FamilyIDFor(bare), indexer.GraphIDFor(prefix)
	bareowner.SeedPublished(t, store, bare, bare, familyID, graphID, prefix)
	family, found, err := catalog.GetRepositoryFamily(ctx, familyID)
	require.NoError(t, err)
	require.True(t, found)
	binding, found, err := catalog.GetDedicatedGraph(ctx, graphID)
	require.NoError(t, err)
	require.True(t, found)
	original, found, err := catalog.GetCheckout(ctx, binding.OwnerCheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	publication, found, err := catalog.DedicatedBasePublication(ctx, graphID)
	require.NoError(t, err)
	require.True(t, found)

	// The recorded target is missing on disk. Recovery fences the old owner
	// and reports the failed migration, while its configured root still exists.
	target := store_sqlite.Checkout{
		CheckoutID: "recorded-target", Incarnation: "target-incarnation", FamilyID: familyID,
		RootPath: filepath.Join(base, "target"), GitDir: filepath.Join(bare, "worktrees", "target"),
		AdminName: "target", HeadRef: "refs/heads/main", State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}
	require.NoError(t, catalog.UpsertCheckout(ctx, target))
	_, err = catalog.StageBareOwnerTransition(ctx, store_sqlite.BareOwnerObservation{
		Graph: binding, PrimaryEpoch: family.PrimaryEpoch, Publication: publication,
		Source:   store_sqlite.DedicatedBaseOwner{CheckoutID: original.CheckoutID, Incarnation: original.Incarnation},
		Target:   store_sqlite.DedicatedBaseOwner{CheckoutID: target.CheckoutID, Incarnation: target.Incarnation},
		BareRoot: bare, CommonDir: bare, TargetRoot: target.RootPath, TargetGitDir: target.GitDir,
		TargetAdminName: target.AdminName, HeadRef: target.HeadRef, ConfigRevision: "previous-configuration",
	})
	require.NoError(t, err)

	announceConfiguredRepos(state)
	state.lifecycle.EnableDeferredSeedRetirements()
	require.Error(t, state.lifecycle.Seed(ctx))
	require.True(t, state.lifecycle.RepositoryAdmissionClosed(prefix))

	watcher, timings := warmupDaemonStateContext(ctx, state, zap.NewNop(), nil, nil)
	if watcher != nil {
		t.Cleanup(func() { _ = watcher.Stop() })
	}
	require.NoError(t, timings.err)
	require.NotNil(t, state.configManager.Global().FindRepoByPath(bare))
	load, found := state.multiIndexer.RepoLoadFor(bare)
	require.True(t, found, "a pending bare-owner transfer must retain its configured root's startup status")
	require.Equal(t, indexer.RepoLoadFailed, load.State)
}
