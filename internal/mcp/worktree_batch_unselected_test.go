//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A session outside a linked worktree edits it by absolute path, without
// selecting its view. The worktree reindexes the files, so the batch must
// report that publication instead of a refused one.
func TestBatchIntoUnselectedWorktreeReportsItsPublication(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	stack := newWorktreeSearchStack(t)
	t.Cleanup(stack.srv.DrainBackground)
	f := &realCheckoutMutationFixture{srv: stack.srv, store: stack.store, primary: stack.primary, worktree: stack.worktree, checkoutID: stack.checkoutID}

	written := f.facade(t, f.primary, "edit", worktreeBatchArgs([]any{
		map[string]any{"op": "edit_file", "path": filepath.Join(f.worktree, "keep.go"), "old_string": "func Keeper() {}", "new_string": "func BatchChanged() {}"},
		map[string]any{"op": "edit_file", "path": filepath.Join(f.worktree, "gone.go"), "old_string": "func Gone() {}", "new_string": "func BatchCaller() { BatchChanged() }"},
	}, "unselected-worktree"))
	payload := lifecycleResultPayload(t, written)
	require.Equal(t, "committed", payload["disk_status"])
	require.NotEqual(t, "failed", payload["graph_status"], "%+v", payload["results"])

	var receipt batchTransactionReceipt
	require.Eventually(t, func() bool {
		var found bool
		var err error
		receipt, found, err = readBatchManifest("unselected-worktree")
		return err == nil && found && receipt.GraphStatus == "fresh"
	}, 20*time.Second, 10*time.Millisecond)
	for _, member := range receipt.Results {
		require.True(t, member.Reindexed)
		require.Empty(t, member.ReindexError)
	}
	require.Len(t, receipt.Files, 2)
	require.Equal(t, receipt.Files[0].ReindexReceipt, receipt.Files[1].ReindexReceipt, "one refresh covers the worktree")
	requireWorktreeBatchGraph(t, f, f.primary, f.worktree, "repo/keep.go::BatchChanged", "repo/gone.go::BatchCaller")
}
