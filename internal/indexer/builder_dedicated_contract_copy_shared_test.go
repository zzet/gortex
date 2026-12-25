package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func asyncClaimedCopyFixture(t *testing.T) (*SparseGenerationBuilder, dedicatedBuilderFixtureRequest, store_sqlite.DedicatedBaseBuildClaim) {
	t.Helper()
	builder, request, _ := privateDedicatedBuilderFixture(t)
	builder.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	request.Identity.ExtractorVersions = builder.extractorVersionsFingerprint()
	ctx := context.Background()
	// Production Open must install the publication schema; do not create it in this fixture.
	catalog := builder.Store.Catalog()
	authority, err := catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: request.Identity.GraphID,
		Owner:   store_sqlite.DedicatedBaseOwner{CheckoutID: request.Identity.CheckoutID, Incarnation: "private-incarnation"},
		Token:   "private-authority-one",
	})
	if err != nil {
		t.Fatal(err)
	}
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: authority, Identity: store_sqlite.DedicatedBaseIdentity{
			TreeOID: request.Identity.TreeOID, ConfigHash: request.Identity.ConfigHash,
			ExtractorVersions: request.Identity.ExtractorVersions, ResolverVersion: request.Identity.ResolverVersion,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "private-attempt-one", ProvenanceCommitOID: request.Identity.ProvenanceCommitOID, CreatedAt: 1,
	})
	if err != nil || claim.GenerationID <= 0 || claim.Status != "allocated" {
		t.Fatalf("initial claim=%+v err=%v", claim, err)
	}
	return builder, request, claim
}

// Certify the primary through the actual installed indexer and raw-owner
// baseline protocol. No header or receipt is fabricated for the positive.
// Without certify the contract inputs stay pending until accept is called.
func indexAsyncCopyPrimary(t *testing.T, b *SparseGenerationBuilder, req dedicatedBuilderFixtureRequest, certify bool) (accept func() error) {
	t.Helper()
	ctx := context.Background()
	idx := New(b.Store, b.Registry, b.Config, b.Logger)
	idx.SetRepoPrefix(req.RepoPrefix)
	idx.SetWorkspaceID(req.WorkspaceID)
	idx.SetProjectID(req.ProjectID)
	idx.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	t.Cleanup(idx.Close)
	result, err := idx.IndexCtx(ctx, req.RootPath)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	pending, found, err := b.Store.ContractInputStateContext(ctx, req.RepoPrefix, "")
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, pending.Accepted)
	mi := NewMultiIndexer(b.Store, b.Registry, search.NewNull(), nil, zap.NewNop())
	mi.repos[req.RepoPrefix] = &RepoMetadata{RepoPrefix: req.RepoPrefix, RootPath: req.RootPath}
	mi.indexers[req.RepoPrefix] = idx
	leases := graphview.NewLeaseManager()
	registration, err := leases.RegisterRawRepositoryOwnerPrepared(graphview.RawRepositoryOwner{RepoPrefix: req.RepoPrefix, RootIdentity: req.RootPath, Incarnation: t.Name()}, nil)
	require.NoError(t, err)
	_, err = leases.CaptureInitialRawRepositorySource(ctx, registration, "accepted-copy-source")
	require.NoError(t, err)
	mi.SetOutputGenerationAuthority(NewOutputGenerationAuthority(leases))
	options := ContractFollowupCaptureOptions{Context: ctx, Store: b.Store, Materializer: &graphview.Materializer{Store: b.Store, Catalog: b.Store.Catalog(), Leases: leases}, MultiIndexer: mi, Registry: b.Registry, Config: b.Config, Logger: b.Logger, Yield: func(ctx context.Context) error { return ctx.Err() }}
	accept = func() error { return reconcilePrimaryContractBaseline(ctx, options, req.RepoPrefix) }
	if !certify {
		return accept
	}
	require.NoError(t, accept())
	accepted, found, err := b.Store.ContractInputStateContext(ctx, req.RepoPrefix, "")
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, accepted.Accepted)
	return accept
}
