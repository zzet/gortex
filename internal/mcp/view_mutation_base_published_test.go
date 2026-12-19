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
)

// The first edit after the committed base is published lands.
//
// The daemon publishes a family's committed base after warm-up; from then on
// the linked worktree's primary base is that base, while its route still
// names a commit layer over generation zero until its coordinator recomposes
// the route. An edit selected in that window is refused at admission as a
// moved route, and an immediate reselection returns the same route. The edit
// must ask the coordinator to recompose, wait for it, and be admitted against
// the recomposed route: the first edit after the publication is written and
// served, not refused.
func TestFirstEditAfterTheCommittedBasePublishesLands(t *testing.T) {
	for _, sampledAdmission := range []bool{false, true} {
		name := "native HEAD evidence"
		if sampledAdmission {
			name = "sampled HEAD admission"
		}
		t.Run(name, func(t *testing.T) {
			fixture, publisher, prefix := newBasePublishingMutationFixture(t)
			if sampledAdmission {
				// Disable only the stat-based proof; Git retains its configured files ref store.
				require.NoError(t, os.Mkdir(filepath.Join(fixture.primary, ".git", "reftable"), 0o755))
			}
			ctx := context.Background()
			before, _, err := fixture.store.Catalog().GetCheckoutRoute(ctx, fixture.checkoutID)
			require.NoError(t, err)

			published := false
			previous := mutationBeforeAdmission
			mutationBeforeAdmission = func(context.Context) {
				if published {
					return
				}
				published = true
				out := publisher.PublishRepo(ctx, prefix)
				require.NoError(t, out.Err)
				require.Empty(t, out.Skipped, "the committed base was not published: %s", out.Skipped)
				require.Positive(t, out.GenerationID)
			}
			t.Cleanup(func() { mutationBeforeAdmission = previous })

			req := mcplib.CallToolRequest{}
			req.Params.Name = "edit_symbol"
			req.Params.Arguments = map[string]any{
				"id": "repo/edit.go::New", "old_source": "func New() {}", "new_source": "func AfterThePublication() {}",
				"require_complete": true,
			}
			reqCtx := WithSessionCWD(WithSessionID(ctx, "first-edit-after-base-publish"), fixture.worktree)
			written, err := fixture.srv.wrapToolHandler(fixture.srv.handleEditSymbol)(reqCtx, req)
			require.NoError(t, err)
			require.NotNil(t, written)
			require.True(t, published, "the base publication was never injected")
			require.False(t, written.IsError, viewResultText(t, written))
			data, err := os.ReadFile(filepath.Join(fixture.worktree, "edit.go"))
			require.NoError(t, err)
			require.Contains(t, string(data), "func AfterThePublication() {}")
			after, _, err := fixture.store.Catalog().GetCheckoutRoute(ctx, fixture.checkoutID)
			require.NoError(t, err)
			require.NotEqual(t, before.RouteEpoch, after.RouteEpoch, "the route was never recomposed over the published base")
			fixture.awaitMutation(t, fixture.worktree, written)
		})
	}
}

// Physical edit_file succeeds directly without entering materialized routed-view
// admission even after a new committed primary base has published ahead of the
// checkout's route.
func TestGuardedByteEditAfterCommittedBasePublicationReselects(t *testing.T) {
	fixture, publisher, prefix := newBasePublishingMutationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	target := filepath.Join(fixture.worktree, "edit.go")
	original, err := os.ReadFile(target)
	require.NoError(t, err)
	primaryPath := filepath.Join(fixture.primary, "edit.go")
	primaryBefore, err := os.ReadFile(primaryPath)
	require.NoError(t, err)
	before, found, err := fixture.store.Catalog().GetCheckoutRoute(ctx, fixture.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	out := publisher.PublishRepo(ctx, prefix)
	require.NoError(t, out.Err)
	require.Empty(t, out.Skipped)
	require.Positive(t, out.GenerationID)

	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_file"
	req.Params.Arguments = map[string]any{
		"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func AfterThePublication() {}",
		"base_sha": gitBlobSHA(original), "expected_occurrences": 1, "format": "json",
	}
	_, eligible := fixture.srv.byteEditRequest(&req, requestFreshness{}, capabilityRequest{})
	require.True(t, eligible, "physical edit_file must use physical byte authority")
	ordinaryAdmissions := 0
	previous := mutationBeforeAdmission
	mutationBeforeAdmission = func(context.Context) { ordinaryAdmissions++ }
	t.Cleanup(func() { mutationBeforeAdmission = previous })
	requestCtx := WithSessionCWD(WithSessionID(ctx, "physical-edit-after-base-publish"), fixture.worktree)
	written, err := fixture.srv.wrapToolHandler(fixture.srv.handleEditFile)(requestCtx, req)
	require.NoError(t, err)
	require.NotNil(t, written)
	require.False(t, written.IsError, viewResultText(t, written))
	require.Zero(t, ordinaryAdmissions, "physical edit_file must not enter materialized routed-view admission")
	fresh := resultFreshness(t, written)
	require.Equal(t, "file", fresh["freshness_scope"])
	require.Equal(t, "pending", fresh["graph_freshness"])
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Contains(t, string(data), "func AfterThePublication() {}")
	primaryAfter, err := os.ReadFile(primaryPath)
	require.NoError(t, err)
	require.Equal(t, primaryBefore, primaryAfter)
	fixture.awaitMutation(t, fixture.worktree, written)
	after, found, err := fixture.store.Catalog().GetCheckoutRoute(ctx, fixture.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, before.RouteEpoch, after.RouteEpoch)
}
