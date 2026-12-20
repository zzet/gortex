package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Dependency invalidations can advance an actor's cumulative inputs without
// changing this source's bytes or receipt. Use the production identity/work
// builders and accepted journal transition, so real capture sees a missing
// key while forced work still owes a read of unchanged source inputs.
func advanceContractCoverageInputs(t *testing.T, store *store_sqlite.Store, repo, path string, scope graph.ContractWorkScope) (graph.ContractWork, graph.ContractInputState) {
	t.Helper()
	ctx := t.Context()
	previous, found, err := store.ContractInputStateContext(ctx, repo, "")
	require.NoError(t, err)
	require.True(t, found)
	receipt, hadReceipt, err := store.ContractBoundaryReceiptContext(ctx, repo, "", path)
	require.NoError(t, err)
	var current *contractBoundaryReceipt
	if hadReceipt {
		var known bool
		current, known, err = contractCorePriorReceipt(receipt, true)
		require.NoError(t, err)
		require.True(t, known)
	}
	scope.Causes = append(scope.Causes, "dependency_input_changed")
	changes := []contractCoreInputChange{{FilePath: path, Deleted: scope.Deleted, Prior: current, Current: current, Delta: contractBoundaryDelta{Scope: scope}}}
	next, changed, err := nextContractCoreInputState(&previous, repo, "", changes)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEqual(t, previous.InputFingerprint, next.InputFingerprint)
	work, err := contractCoreWorkForChanges(0, next, changes)
	require.NoError(t, err)
	require.Len(t, work, 1)
	require.NoError(t, store.BeginContractInputMutationContext(ctx, &previous, next, work))
	require.NoError(t, store.AcceptContractInputMutationContext(ctx, next))
	after, stillHasReceipt, err := store.ContractBoundaryReceiptContext(ctx, repo, "", path)
	require.NoError(t, err)
	require.Equal(t, hadReceipt, stillHasReceipt)
	require.Equal(t, receipt, after, "the forced dependency input leaves the file's source receipt identical")
	accepted, found, err := store.ContractInputStateContext(ctx, repo, "")
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, accepted.Accepted)
	return work[0], accepted
}
