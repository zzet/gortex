package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// selectedBackendOverBuildingTarget is the production shape of a working-tree
// delta's contract journal: a selected backend over a building generation
// whose predecessor (physical0 here) holds an accepted receipt for path.
func selectedBackendOverBuildingTarget(t *testing.T, path string) (*store_sqlite.Store, *contractCoreStorageBackend) {
	t.Helper()
	ctx := context.Background()
	_, store := newSQLiteIndexer(t)
	primary, err := newPrimaryContractCoreStorageBackend(ctx, store, "fixture")
	require.NoError(t, err)
	seed := retryReceiptChange(path, "v0", nil)
	require.NoError(t, primary.BeginBoundaryMutation(ctx, []contractCoreInputChange{seed}))
	require.NoError(t, primary.AcceptBoundaryMutation(ctx))
	generation, target, err := store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: "ref_view", GraphID: "graph-retry", LayerID: "retry", CheckoutID: "linked",
		GenerationKind: DirtyLayerGenerationKind, TreeOID: "tree-retry", CreatedAt: 10,
	})
	require.NoError(t, err)
	require.Positive(t, generation)
	backend, err := newSelectedContractCoreStorageBackend(ctx, target, store, "fixture", "linked")
	require.NoError(t, err)
	return target, backend
}

// retryReceiptChange is one accepted parse of path whose handler input is
// version: every version is a contract-relevant change against the last.
func retryReceiptChange(path, version string, prior *contractBoundaryReceipt) contractCoreInputChange {
	current := &contractBoundaryReceipt{Version: contractBoundaryReceiptVersion, FilePath: path,
		Source: "source-" + version, Policy: "policy", HandlerInputs: map[string]string{"handler": version}}
	return contractCoreInputChange{FilePath: path, SourceFingerprint: current.Source, Prior: prior,
		Current: current, Delta: diffContractBoundaryReceipts(prior, current)}
}
