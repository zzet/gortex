package mcp

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func changeFileCall(t *testing.T, s *Server, operation string, file any, source map[string]any) *mcp.CallToolResult {
	t.Helper()
	args := map[string]any{
		"operation": operation,
		"target":    map[string]any{"file": file},
		"output":    map[string]any{"format": "json"},
	}
	if source != nil {
		args["source"] = source
	}
	res, err := s.handleFacade(t.Context(), "change", makeReq("change", args))
	require.NoError(t, err)
	return res
}
