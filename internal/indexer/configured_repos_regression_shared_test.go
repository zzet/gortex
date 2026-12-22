package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func guardConfiguredOwner(t *testing.T, f *lifecycleFixture, prefix string) {
	t.Helper()
	binding, found, err := f.catalog.GetDedicatedGraph(t.Context(), GraphIDFor(prefix))
	require.NoError(t, err)
	require.True(t, found)
	owner, found, err := f.catalog.GetCheckout(t.Context(), binding.OwnerCheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	_, err = f.catalog.AcquireDedicatedBaseAuthority(t.Context(), store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: binding.GraphID, Owner: store_sqlite.DedicatedBaseOwner{CheckoutID: owner.CheckoutID, Incarnation: owner.Incarnation}, Token: "configured-owner",
	})
	require.NoError(t, err)
}
