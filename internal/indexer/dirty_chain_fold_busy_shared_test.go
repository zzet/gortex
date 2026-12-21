package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Cleanup is local to the fixture's private reservations and never retires the
// routed source chain. A real held fold is released by its own cleanup first.
func (f *coordinatorFixture) copiedGenerationCleanup(t *testing.T, to int64) {
	t.Helper()
	row, found, err := f.catalog.GetViewGeneration(context.Background(), to)
	require.NoError(t, err)
	if found && row.State == store_sqlite.ViewGenerationBuilding {
		require.NoError(t, f.catalog.SetViewGenerationState(context.Background(), to, store_sqlite.ViewGenerationFailed, store_sqlite.ViewGenerationBuilding))
	}
}
