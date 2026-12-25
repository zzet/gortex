//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// A request marks a file it could not read completely by its graph path. The
// mark must reach the answer and name the file wherever the daemon was started:
// a terminal or an MCP client often starts it inside a tracked repository.
func TestPendingMarksDoNotDependOnTheWorkingDirectory(t *testing.T) {
	s, base, _ := explicitFreshnessFixture(t)
	root, ok := s.multiIndexer.RepoRoot("repo")
	require.True(t, ok)
	added := setupMiniRepo(t, "added")
	const file = "repo/keep.go"
	questions := map[string]map[string]any{
		"get_file_summary":    {"path": file, "require_fresh": true, "format": "json"},
		"get_editing_context": {"path": file, "require_fresh": true, "format": "json"},
		"get_callers":         {"id": file + "::Keeper", "require_fresh": true, "format": "json"},
	}
	answer := func(t *testing.T, ctx context.Context, tool string) map[string]any {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Name = tool
		req.Params.Arguments = questions[tool]
		got := s.decorateToolFreshness(ctx, tool, req, mcplib.NewToolResultText(`{"edges":[]}`))
		fields, _ := resultJSON(t, got)["freshness"].(map[string]any)
		return fields
	}
	for _, tc := range []struct{ name, dir string }{
		{"inside the repository", root},
		{"one folder above", filepath.Dir(root)},
		{"elsewhere", t.TempDir()},
		{"inside another tracked repository", added},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dir == added {
				_, err := s.multiIndexer.TrackRepoCtx(t.Context(), config.RepoEntry{Name: "added", Path: added})
				require.NoError(t, err)
			}
			t.Chdir(tc.dir)
			for tool := range questions {
				if tc.dir == root {
					require.Equal(t, "fresh", answer(t, base, tool)["graph_freshness"], "%s without a mark", tool)
				}
				busy := answer(t, markRequestStoreBusy(base, file), tool)
				require.Equal(t, "pending", busy["graph_freshness"], "%s with a busy store", tool)
				require.Equal(t, "store_busy", busy["reason"], tool)
				require.Equal(t, false, busy["complete"], tool)
				require.Equal(t, []any{file}, busy["pending_files"], tool)

				ctx := withRequestProjectionFacts(base)
				markRequestProjectionDeferred(ctx, file, "external_write")
				changed := answer(t, ctx, tool)
				require.Equal(t, "pending", changed["graph_freshness"], "%s with a changed file", tool)
				require.Equal(t, "external_write", changed["file_reason"], tool)
				require.Equal(t, []any{file}, changed["pending_files"], tool)
			}
		})
	}
}

// A question about a symbol looks into a marked file for the symbol's name. It
// reads the file of its own checkout, not one below the working directory.
func TestRelationScopeReadsGraphPathsInTheCheckout(t *testing.T) {
	s, ctx, _ := explicitFreshnessFixture(t)
	root, ok := s.multiIndexer.RepoRoot("repo")
	require.True(t, ok)
	require.NoError(t, os.WriteFile(filepath.Join(root, "edit.go"), []byte("package repo\n\nfunc Old() { Target() }\n"), 0o644))
	decoy := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(decoy, "repo"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(decoy, "repo", "keep.go"), []byte("package repo\n\nfunc Keeper() { Target() }\n"), 0o644))
	for _, dir := range []string{root, decoy} {
		t.Chdir(dir)
		inScope := s.relationScope(ctx, []string{"repo/target.go::Target"}, nil)
		require.True(t, inScope("repo/edit.go"), "its bytes name the symbol")
		require.False(t, inScope("repo/keep.go"), "its bytes do not")
	}
	committed := withRequestView(ctx, &requestView{reader: newBaseGraphReader(s.graph, "repo"), files: &refViewFiles{}})
	inScope := s.relationScope(committed, []string{"repo/target.go::Target"}, nil)
	require.False(t, inScope("repo/edit.go"), "bytes on disk do not change an answer about a commit")
}

// The same mark through the real tools, in the main checkout and in a linked
// worktree, with the daemon running inside the main checkout.
func TestBusyStoreIsReportedByADaemonInsideTheRepository(t *testing.T) {
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
	f := newCleanLinkedSourceFixture(t)
	t.Chdir(f.roots[0])
	id := 200
	for operation, tool := range map[string]string{"summary": "get_file_summary", "editing_context": "get_editing_context"} {
		for _, root := range f.roots[:2] {
			id++
			name := operation + "-" + filepath.Base(root)
			t.Run(name, func(t *testing.T) {
				leaf, ok := f.srv.facades.legacy(tool)
				require.True(t, ok)
				f.srv.facades.capture(leaf.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
					busy := &busySummaryReader{Reader: f.srv.requestBaseReader(ctx)}
					return leaf.handler(WithOverlayView(ctx, graph.NewOverlaidViewWithLayer(busy, nil)), req)
				})
				defer f.srv.facades.capture(leaf.tool, leaf.handler)

				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				result, err := externalVersionRegisteredCall(f.srv, f.session(t, ctx, root, "inside-"+name), id, "read", map[string]any{
					"operation": operation, "target": map[string]any{"file": "main.go"},
					"output": map[string]any{"format": "json", "max_bytes": 0},
				})
				require.NoError(t, err)
				freshness := resultFreshness(t, result)
				require.Equal(t, "pending", freshness["graph_freshness"])
				require.Equal(t, "store_busy", freshness["reason"])
				require.Equal(t, false, freshness["complete"])
				require.Equal(t, []any{"repo/main.go"}, freshness["pending_files"])
			})
		}
	}
}
