//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestContractInventoryCheckpointUnchangedRowsBoundAllocationWork(t *testing.T) {
	small := checkpointOwnedInventory(t, 1, 1)
	large := checkpointOwnedInventory(t, 1, 256)
	requireCheckpointInventoryFullCharge(t, small)
	requireCheckpointInventoryFullCharge(t, large)
	measure := func(values *contractInventoryValues) float64 {
		c := checkpointInventoryConvergence(t, values)
		var retained int64
		allocations := testing.AllocsPerRun(3, func() {
			retained = checkpointInventoryFinish(c)
		})
		require.Positive(t, retained)
		return allocations
	}
	smallAllocs, largeAllocs := measure(small), measure(large)
	t.Logf("actual finish allocations: one owned row=%.0f, 256 owned rows=%.0f", smallAllocs, largeAllocs)
	// Leave room for constant checkpoint bookkeeping while rejecting a second
	// reflective allocation for every unchanged inventory key and value.
	require.LessOrEqual(t, largeAllocs, smallAllocs+32, "unchanged owned inventory checkpoint accounting must not allocate per retained row")
}

func TestContractInventoryCheckpointFullChargeControls(t *testing.T) {
	t.Run("empty-owned", func(t *testing.T) {
		requireCheckpointInventoryFullCharge(t, checkpointOwnedInventory(t, 1, 0))
	})
	t.Run("multiple-repositories", func(t *testing.T) {
		requireCheckpointInventoryFullCharge(t, checkpointOwnedInventory(t, 2, 9))
	})
	t.Run("manual-unpooled-values", func(t *testing.T) {
		values := &contractInventoryValues{entries: map[string]contractInventoryValueEntry{
			"r": {rows: map[string]graph.FileMetaRow{"r/f.go": {FilePath: "r/f.go", ContentHash: "accepted", Errors: strings.Repeat("owned error ", 4096)}}, bytes: 1},
		}, bytes: 1}
		requireCheckpointInventoryFullCharge(t, values)
	})
}
