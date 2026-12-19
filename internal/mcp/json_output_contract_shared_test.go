package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func callFacadeThroughMiddleware(t *testing.T, srv *Server, ctx context.Context, facade string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	h := srv.wrapToolHandler(func(callCtx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return srv.handleFacade(callCtx, facade, req)
	})
	res, err := h(ctx, makeReq(facade, args))
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}
