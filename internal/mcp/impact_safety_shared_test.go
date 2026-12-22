package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func impactSafetyResponse(t *testing.T, ctx context.Context, srv *Server, ids, format string, summaryOnly bool, offset int) string {
	t.Helper()
	res, err := srv.handleEnhancedChangeImpact(ctx, makeReq("explain_change_impact", map[string]any{
		"ids": ids, "format": format, "summary_only": summaryOnly, "offset": offset, "limit": 1, "max_bytes": 0,
	}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	return toolResultText(res)
}
