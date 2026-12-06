// Package bareowner seeds a catalog as written before bare roots mapped to their HEAD worktree.
package bareowner

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func SeedPublished(t testing.TB, store *store_sqlite.Store, bare, common, family, graphID, prefix string) int64 {
	t.Helper()
	ctx := t.Context()
	catalog := store.Catalog()
	require.NoError(t, catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID: family, CommonDirIdentity: common, State: "family_ready",
	}))
	old := store_sqlite.Checkout{
		CheckoutID: "bare-checkout", Incarnation: "bare-incarnation", FamilyID: family,
		RootPath: bare, GitDir: common, AdminName: gitstate.MainAdminName, State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}
	require.NoError(t, catalog.UpsertCheckout(ctx, old))
	require.NoError(t, catalog.UpsertTrackingIntent(ctx, store_sqlite.TrackingIntent{
		IntentID: "original-config", CheckoutID: old.CheckoutID, SourceKind: store_sqlite.IntentSourceManualConfig, SourceLocator: bare, Active: true,
	}))
	require.NoError(t, catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID: graphID, RepoPrefix: prefix, FamilyID: family, OwnerCheckoutID: old.CheckoutID,
		IsPrimaryBase: true, State: store_sqlite.DedicatedGraphReady,
	}))
	authority, err := catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: graphID, Owner: store_sqlite.DedicatedBaseOwner{CheckoutID: old.CheckoutID, Incarnation: old.Incarnation}, Token: "prior",
	})
	require.NoError(t, err)
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: authority, Identity: store_sqlite.DedicatedBaseIdentity{
			TreeOID: "legacy-tree", ConfigHash: "cfg", ExtractorVersions: "versions", ResolverVersion: "v1",
		},
	})
	require.NoError(t, err)
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{Desire: desire, AttemptToken: "legacy-attempt"})
	require.NoError(t, err)
	store.AtGeneration(claim.GenerationID).AddNode(&graph.Node{ID: prefix + ":retained", RepoPrefix: prefix, Kind: graph.KindFunction, Name: "Retained", FilePath: prefix + "/retained.go"})
	require.NoError(t, catalog.PublishViewGeneration(ctx, claim.GenerationID, 1))
	_, err = catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim})
	require.NoError(t, err)
	return claim.GenerationID
}
