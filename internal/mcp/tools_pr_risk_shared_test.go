package mcp

import (
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func callPRRisk(t *testing.T, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "pr_risk"
	req.Params.Arguments = args
	res, err := srv.handlePRRisk(t.Context(), req)
	require.NoError(t, err)
	return res
}
