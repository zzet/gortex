package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graphview"
)

// routedEnrichmentCtx materializes the fixture's worktree route and returns a
// context carrying it, the shape the middleware installs for a request whose
// cwd is the worktree.
func routedEnrichmentCtx(t *testing.T, stack *viewStack) context.Context {
	t.Helper()
	ctx, _ := routedEnrichmentView(t, stack)
	return ctx
}

// routedEnrichmentView is routedEnrichmentCtx plus the view itself, for the
// tests that inspect what the request recorded against it.
func routedEnrichmentView(t *testing.T, stack *viewStack) (context.Context, *requestView) {
	t.Helper()
	materialized, err := stack.srv.materializer.MaterializeCheckout(context.Background(), viewTestWorktree)
	if err != nil {
		t.Fatalf("MaterializeCheckout: %v", err)
	}
	t.Cleanup(materialized.Close)
	view := &requestView{
		kind:         requestViewKindWorktree,
		reader:       materialized.Reader,
		materialized: materialized,
		viewRoot:     stack.worktreeRoot,
		rider:        &graphview.ViewRider{CheckoutID: viewTestWorktree, Exact: true},
	}
	return withRequestView(context.Background(), view), view
}

// writeCoverProfile drops a syntactically valid Go cover profile into root and
// returns its absolute path. The fixture repositories carry no go.mod, so the
// module path resolves empty and nothing is stamped — which is exactly right
// for the tests here: they are about which ROOT the profile was resolved
// against and what the answer declares, not about the projection itself.
func writeCoverProfile(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, "cover.out")
	body := "mode: set\nexample.com/m/keep.go:3.16,3.18 1 1\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write cover profile: %v", err)
	}
	return path
}

func enrichmentPayload(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("handler returned an error result: %s", viewResultText(t, res))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(viewResultText(t, res)), &payload); err != nil {
		t.Fatalf("decode result: %v (%s)", err, viewResultText(t, res))
	}
	return payload
}
