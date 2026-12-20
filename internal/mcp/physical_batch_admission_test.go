//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// A v2 journal opts recovery into physical authority even when the generation
// is positive. Both public shapes must still produce a routed v1 transaction.
func TestNewTextBatchKeepsRoutedAuthority(t *testing.T) {
	for _, shape := range []string{"edit", "batch_edit"} {
		t.Run(shape, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			t.Cleanup(f.srv.DrainBackground)
			changes := worktreeBatchChanges("New")
			args := worktreeBatchArgs(changes, physicalTestID)
			if shape == "batch_edit" {
				t.Setenv("GORTEX_TOOLS", "full")
				f = restartPhysicalBatch(t, f)
				args = map[string]any{"edits": changes, "transaction_id": physicalTestID}
			}
			written := f.facade(t, f.worktree, shape, args)
			require.Equal(t, "committed", lifecycleResultPayload(t, written)["disk_status"])
			data, err := os.ReadFile(batchManifestPath(physicalTestID))
			require.NoError(t, err)
			var routed batchTransactionReceipt
			require.NoError(t, json.Unmarshal(data, &routed))
			require.Equal(t, 1, routed.Version)
			require.Positive(t, routed.CheckoutGeneration)
			require.Equal(t, f.checkoutID, routed.CheckoutID)
			requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			requireWorktreeBatchFile(t, f.primary, "edit.go", "package repo\n\nfunc Old() {}\n", 0o600)
		})
	}
}
