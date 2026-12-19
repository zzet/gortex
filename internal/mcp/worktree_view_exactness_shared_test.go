package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type worktreeSymbolAnswer struct {
	old, current bool
	rider        map[string]any
}

// Probe the graph reader selected by the normal graph request middleware.
// Neither source projection nor lexical name matching can supply these nodes.
func probeWorktreeSymbols(t *testing.T, f *realCheckoutMutationFixture, root string, view map[string]any, old, current string) worktreeSymbolAnswer {
	t.Helper()
	var answer worktreeSymbolAnswer
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	if view != nil {
		req.Params.Arguments = map[string]any{"view": view}
	}
	ctx := WithSessionCWD(WithSessionID(t.Context(), "worktree-exactness-reader"), root)
	res, err := f.srv.wrapToolHandler(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		reader := f.srv.readerFor(ctx)
		answer.old = hasNode(reader, old)
		answer.current = hasNode(reader, current)
		return mcplib.NewToolResultText(`{"ok":true}`), nil
	})(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	answer.rider = linkedPendingRider(t, res)
	return answer
}
