package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/forge"
)

// withSeams swaps the forge func-var seam for the duration of the test so
// no network call is made; the originals are restored on cleanup.
func withSeams(t *testing.T, list func(context.Context, string, forge.ListOpts) ([]forge.PR, error), files func(context.Context, string, int) ([]string, error)) {
	t.Helper()
	origList, origFiles := forgeList, forgeFiles
	if list != nil {
		forgeList = list
	}
	if files != nil {
		forgeFiles = files
	}
	t.Cleanup(func() { forgeList, forgeFiles = origList, origFiles })
}

func callPRTool(t *testing.T, srv *Server, name string, h func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error), args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := h(t.Context(), req)
	require.NoError(t, err)
	return res
}

func unmarshalPRResult(t *testing.T, res *mcplib.CallToolResult, v any) {
	t.Helper()
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), v))
}
