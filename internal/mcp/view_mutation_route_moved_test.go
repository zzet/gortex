//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// The route moves between an edit's view selection and its admission (a
// rebuild publishes in between, as a base advance does). Admission is refused
// as a moved route, the edit selects its view once more and is admitted
// against the new route; nothing is refused and the edit lands.
func TestEditAdmissionToleratesARouteMovedAfterSelection(t *testing.T) {
	fixture := newRealCheckoutMutationFixture(t)
	cwd := fixture.worktree
	ctx := context.Background()
	before, _, err := fixture.store.Catalog().GetCheckoutRoute(ctx, fixture.checkoutID)
	require.NoError(t, err)

	moved := false
	previous := mutationBeforeAdmission
	mutationBeforeAdmission = func(context.Context) {
		if moved {
			return
		}
		moved = true
		require.NoError(t, os.WriteFile(filepath.Join(fixture.worktree, "moved.go"), []byte("package repo\n\nfunc Moved() {}\n"), 0o644))
		ticket, err := fixture.srv.lifecycle.RequestCheckoutRefresh(ctx, fixture.checkoutID, fixture.worktree)
		require.NoError(t, err)
		select {
		case result := <-ticket.Ticket.Done:
			require.NoError(t, result.Err)
		case <-time.After(20 * time.Second):
			t.Fatal("the injected route move never published")
		}
	}
	t.Cleanup(func() { mutationBeforeAdmission = previous })

	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_symbol"
	req.Params.Arguments = map[string]any{
		"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func AdmittedAfterAMove() {}",
		"require_complete": true,
	}
	reqCtx := WithSessionCWD(WithSessionID(context.Background(), "route-moved-after-selection"), cwd)
	written, err := fixture.srv.wrapToolHandler(fixture.srv.handleEditSymbol)(reqCtx, req)
	require.NoError(t, err)
	require.NotNil(t, written)
	require.True(t, moved, "the route move was never injected")
	require.False(t, written.IsError, viewResultText(t, written))
	after, _, err := fixture.store.Catalog().GetCheckoutRoute(ctx, fixture.checkoutID)
	require.NoError(t, err)
	require.NotEqual(t, before.RouteEpoch, after.RouteEpoch)
	data, err := os.ReadFile(filepath.Join(fixture.worktree, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(data), "func AdmittedAfterAMove() {}")
	fixture.awaitMutation(t, cwd, written)
}

func TestEditFileWaitsAfterReadyRouteWithdrawn(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	fixture := newRealCheckoutMutationFixture(t)
	require.NotNil(t, fixture.srv.MCPServer().GetTool("edit_symbol"))
	catalog := fixture.store.Catalog()
	route := func(ctx context.Context) store_sqlite.CheckoutRoute {
		row, found, err := catalog.GetCheckoutRoute(ctx, fixture.checkoutID)
		require.NoError(t, err)
		require.True(t, found)
		return row
	}
	read := func(path string) []byte {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return data
	}
	primaryFile := filepath.Join(fixture.primary, "edit.go")
	linkedFile := filepath.Join(fixture.worktree, "edit.go")
	primaryBefore, linkedBefore := read(primaryFile), read(linkedFile)
	before := route(t.Context())
	require.True(t, graphview.RouteReady(before))

	withdrawn := false
	fixture.srv.viewRouteGatePassed = func(ctx context.Context, checkoutID string) {
		if withdrawn {
			return
		}
		require.Equal(t, fixture.checkoutID, checkoutID)
		require.Equal(t, before, route(ctx))
		require.NoError(t, catalog.FlipCheckoutRouteSlot(ctx, store_sqlite.FlipCheckoutRouteSlotRequest{
			CheckoutID:         checkoutID,
			Slot:               store_sqlite.RouteSlotDirty,
			ExpectedRouteEpoch: before.RouteEpoch,
			State:              store_sqlite.RoutePending,
		}))
		withdrawn = true
	}

	var republished store_sqlite.CheckoutRoute
	waits := 0
	fixture.srv.mutationRouteWaitEntered = func(ctx context.Context) {
		waits++
		require.Equal(t, 1, waits)
		require.True(t, withdrawn)
		pending := route(ctx)
		require.Equal(t, before.RouteEpoch+1, pending.RouteEpoch)
		require.Equal(t, store_sqlite.RoutePending, pending.State)
		require.Equal(t, before.CommitGenerationID, pending.CommitGenerationID)
		require.Zero(t, pending.DirtyGenerationID)
		require.Equal(t, linkedBefore, read(linkedFile), "the edit changed disk before its route was ready")
		require.Equal(t, primaryBefore, read(primaryFile))

		require.NoError(t, catalog.FlipCheckoutRouteSlot(ctx, store_sqlite.FlipCheckoutRouteSlotRequest{
			CheckoutID:         fixture.checkoutID,
			Slot:               store_sqlite.RouteSlotDirty,
			GenerationID:       before.DirtyGenerationID,
			ExpectedRouteEpoch: pending.RouteEpoch,
			State:              store_sqlite.RouteActive,
		}))
		republished = route(ctx)
		require.True(t, graphview.RouteReady(republished))
		require.Equal(t, pending.RouteEpoch+1, republished.RouteEpoch)
		require.Equal(t, before.CommitGenerationID, republished.CommitGenerationID)
		require.Equal(t, before.DirtyGenerationID, republished.DirtyGenerationID)
	}

	session := guardE2ESession(t, fixture.srv, "edit-file-withdrawn-route")
	ctx, cancel := context.WithTimeout(WithSessionCWD(session, fixture.worktree), 30*time.Second)
	defer cancel()
	written := guardE2ECall(t, fixture.srv, ctx, 2, "edit_symbol", map[string]any{
		"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func EditedAfterRepublish() {}",
		"require_complete": true,
	})
	fixture.srv.viewRouteGatePassed = nil
	fixture.srv.mutationRouteWaitEntered = nil
	require.Equal(t, 1, waits, "registered edit did not wait for the withdrawn route")
	require.False(t, written.IsError, viewResultText(t, written))
	fixture.awaitMutation(t, fixture.worktree, written)
	after := route(t.Context())
	require.True(t, graphview.RouteReady(after))
	require.Greater(t, after.RouteEpoch, republished.RouteEpoch)
	require.NotEqual(t, republished.DirtyGenerationID, after.DirtyGenerationID)
	require.Contains(t, string(read(linkedFile)), "func EditedAfterRepublish() {}")
	require.Equal(t, primaryBefore, read(primaryFile))
}
