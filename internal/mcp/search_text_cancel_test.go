//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// A cancelled scan returns only the matches it had reached, so neither tool
// may answer with them as if the whole corpus had been searched.
func TestTextScanToolsReportACancelledRequest(t *testing.T) {
	srv := setupDeclServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := srv.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "helperFn("}))
	require.ErrorIs(t, err, context.Canceled)
	_, err = srv.handleFindDeclaration(ctx, makeReq("find_declaration", map[string]any{"use_site": "helperFn("}))
	require.ErrorIs(t, err, context.Canceled)
	_, err = srv.handleFindDeclaration(ctx, makeReq("find_declaration", map[string]any{"use_site": `helperFn\(`, "regex": true}))
	require.ErrorIs(t, err, context.Canceled)
}
