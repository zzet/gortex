package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func byteFixtureIncarnation(t *testing.T, f *coordinatorFixture) string {
	t.Helper()
	row, found, err := f.catalog.GetCheckout(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	return row.Incarnation
}
