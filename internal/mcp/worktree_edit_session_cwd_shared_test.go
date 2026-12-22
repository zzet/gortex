package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// retireRoute flips the worktree checkout's route to Retired with both
// generation slots zeroed: the checkout row itself stays ready+automatic,
// but no generation stack can serve it anymore.
func retireRoute(t *testing.T, stack *viewStack) {
	t.Helper()
	require.NoError(t, stack.srv.materializer.Catalog.UpsertCheckoutRoute(
		context.Background(), store_sqlite.CheckoutRoute{
			CheckoutID: viewTestWorktree,
			GraphID:    stack.graphID,
			State:      store_sqlite.RouteRetired,
		}))
}

// routeRefusalContext gives an unavailable-route fixture enough time to
// exercise admission without spending the normal one-minute tool budget.
func routeRefusalContext(t *testing.T, cwd, tool string) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(
		WithSessionCWD(WithSessionID(context.Background(), viewTestSession), cwd),
		transportDeadlineMargin+mutationRouteWaitMargin+400*time.Millisecond)
	t.Cleanup(cancel)
	return WithAuthorizedToolCall(ctx, tool)
}
