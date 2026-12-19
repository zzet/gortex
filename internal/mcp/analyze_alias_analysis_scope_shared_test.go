package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
)

// installProcessesForTest publishes a synthetic process result under the
// same graph-token discipline installCommunitiesForTest uses: getProcesses
// rejects a snapshot that is not tied to the current graph revision, so a
// bare s.processes assignment reads back as nil.
func installProcessesForTest(s *Server, processes *analysis.ProcessResult) {
	s.analysisMu.Lock()
	defer s.analysisMu.Unlock()

	s.processes = processes
	s.communitiesToken = s.currentCommunityToken()
	s.analysisEpoch++
}

// runToolOK drives a handler and returns its response text plus the
// scope_applied meta value, failing the test on any tool error.
func runToolOK(t *testing.T, srv *Server, ctx context.Context, name string, args map[string]any,
	h func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error),
) (string, string) {
	t.Helper()
	res, err := h(ctx, makeReq(name, args))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError, "%s %v errored: %s", name, args, toolResultText(res))
	applied := ""
	if res.Meta != nil {
		applied, _ = res.Meta.AdditionalFields["scope_applied"].(string)
	}
	return toolResultText(res), applied
}
