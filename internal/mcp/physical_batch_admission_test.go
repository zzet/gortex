//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/platform"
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
			// With no route, a physical admission regression would install both
			// changes here. Leave the caller time to return the routed refusal.
			open := freezePhysicalBatchRoute(t, f, "cold")
			cold := mcplib.CallToolRequest{}
			cold.Params.Name = shape
			args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
			cold.Params.Arguments = args
			ctx, cancel := context.WithTimeout(WithSessionCWD(WithSessionID(t.Context(), "cold-"+shape), f.worktree), mutationRouteWaitMargin)
			defer cancel()
			tool := f.srv.mcpServer.GetTool(shape)
			require.NotNil(t, tool)
			refused, err := tool.Handler(ctx, cold)
			require.NoError(t, err)
			require.True(t, refused.IsError, "%+v", refused.Content)
			require.Contains(t, viewResultText(t, refused), "view_building")
			require.NoFileExists(t, batchManifestPath(physicalTestID))
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			requireNoPhysicalStages(t, f.worktree)
			open()
			require.Eventually(t, func() bool {
				route, found, err := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
				return err == nil && found && graphview.RouteReady(route)
			}, 15*time.Second, 20*time.Millisecond)
			delete(args, "view")
			written := f.facade(t, f.worktree, shape, args)
			require.Equal(t, "committed", lifecycleResultPayload(t, written)["disk_status"])
			data, err := platform.ReadFile(batchManifestPath(physicalTestID))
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
