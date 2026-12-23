package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// workspaceBoundContext returns a request context whose session is bound to
// workspace ws.
func workspaceBoundContext(s *Server, sessionID, ws string) context.Context {
	ctx := WithSessionID(context.Background(), sessionID)
	sess := s.sessionFor(ctx)
	sess.mu.Lock()
	sess.scopeResolved = true
	sess.scopeBound = true
	sess.scopeWorkspaceID = ws
	sess.mu.Unlock()
	return ctx
}

func callInContext(t *testing.T, ctx context.Context, h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) *mcp.CallToolResult {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := h(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}
