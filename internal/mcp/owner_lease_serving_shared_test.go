package mcp

import (
	"context"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graphview"
)

// viewStackOwner is the registered owner of the fixture's indexed repository:
// the dedicated graph the catalog rows name, with the primary checkout's
// identity. It is what CloseRepositoryAdmission is addressed by.
func viewStackOwner(stack *viewStack) graphview.RepositoryOwner {
	return graphview.RepositoryOwner{
		GraphID:     stack.graphID,
		CheckoutID:  viewTestPrimary,
		Incarnation: "inc-primary",
		RepoPrefix:  "repo",
	}
}

func registerViewStackOwner(t *testing.T, stack *viewStack) graphview.RepositoryOwner {
	t.Helper()
	owner := viewStackOwner(stack)
	if err := stack.leases.RegisterRepositoryOwner(owner); err != nil {
		t.Fatalf("RegisterRepositoryOwner: %v", err)
	}
	return owner
}

func assertDrains(t *testing.T, drain *graphview.RepositoryDrain, what string) {
	t.Helper()
	select {
	case <-drain.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("the repository never drained after %s", what)
	}
}

// callWithViewContext is callWithView with the caller's own context, so a test
// can cancel the request the way a client hanging up does.
func (v *viewStack) callWithViewContext(
	t *testing.T,
	ctx context.Context,
	tool string,
	leaf func(ctx context.Context) (*mcplib.CallToolResult, error),
) (*mcplib.CallToolResult, error) {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = map[string]any{}
	handler := v.srv.wrapToolHandler(func(hctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		return leaf(hctx)
	})
	return handler(ctx, req)
}
