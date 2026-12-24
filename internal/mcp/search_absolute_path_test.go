//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type absolutePathTool struct {
	name    string
	args    map[string]any
	handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)
}

// absolutePathTools lists every tool whose `path` narrows a search, each asking
// for the function Keeper of keep.go.
func absolutePathTools(srv *Server) []absolutePathTool {
	return []absolutePathTool{
		{"search_text", map[string]any{"query": "Keeper"}, srv.handleSearchText},
		{"search_symbols", map[string]any{"query": "Keeper"}, srv.handleSearchSymbols},
		{"find_files", map[string]any{"query": "keep"}, srv.handleFindFiles},
		{"smart_context", map[string]any{"task": "change Keeper"}, srv.handleSmartContext},
	}
}

func worktreeViewHint(root string) string {
	return fmt.Sprintf(`view:{kind:"worktree",path:%q}`, root)
}

func TestAbsolutePathFilterMapsToTheTrackedRepository(t *testing.T) {
	stack := newViewStackWithSibling(t)
	outside := filepath.Dir(stack.repoRoot)
	for _, tool := range absolutePathTools(stack.srv) {
		for name, tc := range map[string]struct{ cwd, path string }{
			"file from outside":      {outside, filepath.Join(stack.repoRoot, "keep.go")},
			"root from outside":      {outside, stack.repoRoot},
			"file from its own repo": {stack.repoRoot, filepath.Join(stack.repoRoot, "keep.go")},
			"file from a sibling":    {stack.siblingRoot, filepath.Join(stack.repoRoot, "keep.go")},
		} {
			t.Run(tool.name+"/"+name, func(t *testing.T) {
				res, err := stack.callHandler(t, tc.cwd, tool.name,
					cloneArgsWith(tool.args, map[string]any{"path": tc.path, "format": "json"}), tool.handler)
				require.NoError(t, err)
				text := viewResultText(t, res)
				require.False(t, res.IsError, text)
				require.Contains(t, text, "repo/keep.go")
			})
		}
	}

	t.Run("inline path clause", func(t *testing.T) {
		res, err := stack.callHandler(t, outside, "search_symbols", map[string]any{
			"query": "Keeper path:" + filepath.Join(stack.repoRoot, "keep.go"), "format": "json",
		}, stack.srv.handleSearchSymbols)
		require.NoError(t, err)
		require.Contains(t, viewResultText(t, res), "repo/keep.go::Keeper")
		require.NotContains(t, viewResultText(t, res), "filters_relaxed")
	})

	// A leading slash that names no tracked root stays repository-relative.
	t.Run("rooted repository-relative path", func(t *testing.T) {
		res, err := stack.callHandler(t, outside, "search_text", map[string]any{
			"query": "Keeper", "repo": "repo", "path": "/keep.go", "format": "json",
		}, stack.srv.handleSearchText)
		require.NoError(t, err)
		require.Equal(t, []string{"repo/keep.go"}, searchTextMatchPaths(t, res))
	})
}

func TestAbsolutePathFilterInAnotherWorktreeNamesItsView(t *testing.T) {
	stack := newViewStackWithSibling(t)
	second := filepath.Join(stack.repoRoot, ".worktrees", "second")
	require.NoError(t, os.MkdirAll(second, 0o755))
	require.NoError(t, stack.store.Catalog().UpsertCheckout(context.Background(), store_sqlite.Checkout{
		CheckoutID: "wt-second", Incarnation: "inc-second", FamilyID: viewTestFamily, RootPath: second,
		GitDir: filepath.Join(stack.repoRoot, ".git", "worktrees", "second"), AdminName: "second",
		State:       store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic, LastSeen: 101,
	}))

	for _, tool := range absolutePathTools(stack.srv) {
		for name, tc := range map[string]struct{ cwd, root string }{
			"from the primary":           {stack.repoRoot, stack.worktreeRoot},
			"nested in the primary root": {stack.repoRoot, second},
			"from a different worktree":  {stack.worktreeRoot, second},
		} {
			t.Run(tool.name+"/"+name, func(t *testing.T) {
				res, err := stack.callHandler(t, tc.cwd, tool.name,
					cloneArgsWith(tool.args, map[string]any{"path": filepath.Join(tc.root, "keep.go"), "format": "json"}), tool.handler)
				require.NoError(t, err)
				text := viewResultText(t, res)
				require.True(t, res.IsError, text)
				require.Contains(t, text, worktreeViewHint(tc.root))
			})
		}
	}

	// A session whose own graph is behind selects the source lane first.
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	for _, tool := range absolutePathTools(stack.srv)[:2] {
		t.Run(tool.name+"/from a worktree with a pending graph", func(t *testing.T) {
			res, err := stack.callHandler(t, stack.worktreeRoot, tool.name,
				cloneArgsWith(tool.args, map[string]any{"path": filepath.Join(second, "keep.go"), "format": "json"}), tool.handler)
			require.NoError(t, err)
			require.True(t, res.IsError, viewResultText(t, res))
			require.Contains(t, viewResultText(t, res), worktreeViewHint(second))
		})
	}
}

func TestScopeNoteNamesTheSearchedRoot(t *testing.T) {
	stack := newViewStackWithSibling(t)
	outside := filepath.Dir(stack.repoRoot)
	res, err := stack.callHandler(t, outside, "search_text", map[string]any{
		"query": "OnlyInAWorktree", "repo": "repo", "path": "keep.go", "format": "json",
	}, stack.srv.handleSearchText)
	require.NoError(t, err)
	note, _ := unmarshalResult(t, res)["scope_note"].(string)
	require.Contains(t, note, "active scope (repo:repo)")
	require.Contains(t, note, stack.repoRoot)
	require.Contains(t, note, `view:{kind:"worktree",path:"/path/to/worktree"}`)
}
