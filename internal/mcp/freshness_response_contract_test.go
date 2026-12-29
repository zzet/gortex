//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func TestFreshnessResponseContractNormalizesFileReadPaths(t *testing.T) {
	for _, tool := range []string{"read_file", "get_file_summary", "get_editing_context"} {
		t.Run(tool, func(t *testing.T) {
			s, root := newRelationFixture(t)
			path := filepath.Join(root, "target.go")
			s.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{path: {Generation: 1, AckAt: time.Now()}}})
			handlers := map[string]func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){"read_file": s.handleReadFile, "get_file_summary": s.handleGetFileSummary, "get_editing_context": s.handleGetEditingContext}
			for _, target := range []string{"target.go", path} {
				for _, scope := range []string{"", "file"} {
					t.Run(target+"/scope_"+scope, func(t *testing.T) {
						req := mcp.CallToolRequest{}
						req.Params.Name = tool
						arguments := map[string]any{"path": target, "format": "json"}
						expectedScope := "relations"
						if tool == "read_file" {
							expectedScope = "file"
						}
						if scope != "" {
							arguments["freshness_scope"] = scope
							expectedScope = scope
						}
						req.Params.Arguments = arguments
						res, err := s.wrapToolHandler(handlers[tool])(t.Context(), req)
						require.NoError(t, err)
						require.False(t, res.IsError, resultText(res))
						freshness, ok := resultJSON(t, res)["freshness"].(map[string]any)
						require.True(t, ok, "pending file read lacks freshness: %s", resultText(res))
						if tool == "read_file" {
							require.Equal(t, "exact", freshness["content_freshness"])
							require.NotContains(t, freshness, "stale")
						} else {
							require.NotContains(t, freshness, "content_freshness")
						}
						require.Equal(t, "pending", freshness["graph_freshness"])
						require.Equal(t, expectedScope, freshness["freshness_scope"])
						require.EqualValues(t, 1, freshness["pending_file_count"])
						require.Equal(t, []any{"target.go"}, freshness["pending_files"])
					})
				}
			}
		})
	}
}

func TestFreshnessResponseContractTruncatedReadIsNotExact(t *testing.T) {
	s, root := newRelationFixture(t)
	path := filepath.Join(root, "target.go")
	s.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{path: {Generation: 1, AckAt: time.Now()}}})
	ctx := withRequestProjectionFacts(t.Context())
	read := s.wrapToolHandler(s.handleReadFile)
	args := map[string]any{"path": "target.go", "format": "json"}
	first, err := read(ctx, makeReq("read_file", args))
	require.NoError(t, err)
	require.Equal(t, "exact", resultJSON(t, first)["freshness"].(map[string]any)["content_freshness"])

	args["max_chars"] = float64(4)
	res, err := read(ctx, makeReq("read_file", args))
	require.NoError(t, err)
	answer := resultJSON(t, res)
	require.Equal(t, true, answer["content_truncated"])
	freshness := answer["freshness"].(map[string]any)
	require.Equal(t, "pending", freshness["graph_freshness"])
	require.NotContains(t, freshness, "content_freshness")

	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("// updated\n", 500)), 0o600))
	res, err = read(ctx, makeReq("read_file", map[string]any{"path": "target.go", "format": "json", "max_bytes": float64(350)}))
	require.NoError(t, err)
	answer = resultJSON(t, res)
	require.NotContains(t, answer, "content")
	freshness = answer["freshness"].(map[string]any)
	require.Equal(t, "pending", freshness["graph_freshness"])
	require.NotContains(t, freshness, "content_freshness")
}

func TestFreshnessResponseContractRequireFreshRefusalNamesSelectedTier(t *testing.T) {
	for _, scope := range []string{"file", "relations", "derived"} {
		t.Run(scope, func(t *testing.T) {
			s, root := newRelationFixture(t)
			s.SetWatcher(&watchedTierFixture{paths: map[string]indexer.MutationTierState{
				filepath.Join(root, "target.go"): {Generation: 1, AckAt: time.Now()},
			}})
			req := mcp.CallToolRequest{}
			req.Params.Name = "read_file"
			req.Params.Arguments = map[string]any{
				"path": "target.go", "require_fresh": true, "freshness_scope": scope,
				"wait_deadline": time.Now().Add(50 * time.Millisecond).Format(time.RFC3339Nano),
			}
			res, err := s.wrapToolHandler(s.handleReadFile)(t.Context(), req)
			require.NoError(t, err)
			require.True(t, res.IsError, "pending %s tier must refuse require_fresh", scope)
			require.Contains(t, resultText(res), "require_fresh: "+scope+": pending (1 files)")
		})
	}
}
