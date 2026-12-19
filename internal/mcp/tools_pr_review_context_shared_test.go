package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// callPRReviewContext invokes the registered pr_review_context tool through
// the full dispatch path and asserts no transport error.
func callPRReviewContext(t *testing.T, srv *Server, ctx context.Context, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	return callToolByName(t, srv, ctx, "pr_review_context", args)
}
