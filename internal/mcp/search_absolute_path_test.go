//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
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
			"glob from a sibling":    {stack.siblingRoot, filepath.Join(stack.repoRoot, "ke?p.go")},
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

	t.Run("root in either letter case keeps the file filter", func(t *testing.T) {
		prior := pathkey.CaseInsensitivePaths
		pathkey.CaseInsensitivePaths = true
		t.Cleanup(func() { pathkey.CaseInsensitivePaths = prior })
		variant := filepath.Join(outside, "REPO")
		for _, tool := range absolutePathTools(stack.srv) {
			for path, found := range map[string]bool{
				filepath.Join(stack.repoRoot, "edit.go"): false,
				filepath.Join(variant, "edit.go"):        false,
				filepath.Join(variant, "keep.go"):        true,
				variant:                                  true,
			} {
				t.Run(tool.name+strings.TrimPrefix(path, outside), func(t *testing.T) {
					res, err := stack.callHandler(t, stack.repoRoot, tool.name,
						cloneArgsWith(tool.args, map[string]any{"path": path, "format": "json"}), tool.handler)
					require.NoError(t, err)
					text := viewResultText(t, res)
					require.False(t, res.IsError, text)
					require.Equal(t, found, strings.Contains(text, "repo/keep.go"), text)
				})
			}
		}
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

func TestAbsolutePathFilterNarrowsToAFolder(t *testing.T) {
	stack := newViewStackWithSibling(t)
	var files []string
	for _, dir := range []string{"sub", "submarine"} {
		file := filepath.Join(stack.repoRoot, dir, "keep.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte("package "+dir+"\n\nfunc Keeper() {}\n"), 0o644))
		files = append(files, file)
	}
	_, err := stack.srv.multiIndexer.IncrementalReindexRepoObserved("repo", files, nil)
	require.NoError(t, err)
	for _, tool := range absolutePathTools(stack.srv) {
		t.Run(tool.name, func(t *testing.T) {
			res, err := stack.callHandler(t, stack.repoRoot, tool.name,
				cloneArgsWith(tool.args, map[string]any{"path": filepath.Join(stack.repoRoot, "sub"), "format": "json"}), tool.handler)
			require.NoError(t, err)
			text := viewResultText(t, res)
			require.False(t, res.IsError, text)
			require.Contains(t, text, "repo/sub/keep.go")
			require.NotContains(t, text, "repo/submarine/keep.go")
			require.NotContains(t, text, "repo/keep.go")
		})
	}
}

func TestAbsolutePathFilterInAnotherWorkspaceShowsNothing(t *testing.T) {
	stack := newViewStackWithSibling(t)
	for _, tool := range absolutePathTools(stack.srv) {
		args := cloneArgsWith(tool.args, map[string]any{"path": filepath.Join(stack.otherRoot, "other.go"), "format": "json"})
		for key, value := range map[string]string{"query": "Other", "task": "change Other"} {
			if _, ok := args[key]; ok {
				args[key] = value
			}
		}
		for name, tc := range map[string]struct {
			cwd   string
			found bool
		}{
			"from its own workspace": {stack.otherRoot, true},
			"from another workspace": {stack.repoRoot, false},
		} {
			t.Run(tool.name+"/"+name, func(t *testing.T) {
				res, err := stack.callHandler(t, tc.cwd, tool.name, args, tool.handler)
				require.NoError(t, err)
				text := viewResultText(t, res)
				require.Equal(t, tc.found, strings.Contains(text, "other/other.go"), text)
			})
		}
	}
}

func TestAbsolutePathFilterInAnotherWorktreeNamesItsView(t *testing.T) {
	stack := newViewStackWithSibling(t)
	second := filepath.Join(stack.repoRoot, ".worktrees", "second")
	inner := filepath.Join(stack.worktreeRoot, ".worktrees", "inner")
	for name, root := range map[string]string{"second": second, "inner": inner} {
		gitDir := filepath.Join(stack.repoRoot, ".git", "worktrees", name)
		require.NoError(t, os.MkdirAll(root, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "keep.go"), []byte("package repo\n\nfunc Keeper() {}\n"), 0o644))
		require.NoError(t, stack.store.Catalog().UpsertCheckout(context.Background(), store_sqlite.Checkout{
			CheckoutID: "wt-" + name, Incarnation: "inc-" + name, FamilyID: viewTestFamily, RootPath: root,
			GitDir: gitDir, AdminName: name,
			State:       store_sqlite.CheckoutStateReady,
			DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic, LastSeen: 101,
		}))
	}
	link := filepath.Join(stack.repoRoot, "linked")
	require.NoError(t, os.Symlink(stack.worktreeRoot, link))

	for _, tool := range absolutePathTools(stack.srv) {
		for name, tc := range map[string]struct{ cwd, root string }{
			"from the primary":           {stack.repoRoot, stack.worktreeRoot},
			"nested in the primary root": {stack.repoRoot, second},
			"from a different worktree":  {stack.worktreeRoot, second},
			"nested in its own worktree": {stack.worktreeRoot, inner},
		} {
			for kind, path := range map[string]string{"file": filepath.Join(tc.root, "keep.go"), "root": tc.root} {
				t.Run(tool.name+"/"+name+"/"+kind, func(t *testing.T) {
					res, err := stack.callHandler(t, tc.cwd, tool.name,
						cloneArgsWith(tool.args, map[string]any{"path": path, "format": "json"}), tool.handler)
					require.NoError(t, err)
					text := viewResultText(t, res)
					require.True(t, res.IsError, text)
					require.Contains(t, text, worktreeViewHint(tc.root))
				})
			}
		}

		// A link in the primary that leads into the session's worktree is no other checkout.
		t.Run(tool.name+"/link into its own worktree", func(t *testing.T) {
			res, err := stack.callHandler(t, stack.worktreeRoot, tool.name,
				cloneArgsWith(tool.args, map[string]any{"path": filepath.Join(link, "keep.go"), "format": "json"}), tool.handler)
			require.NoError(t, err)
			require.NotContains(t, viewResultText(t, res), string(graphview.CodeSelectorConflict))
		})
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

// A worktree of a repository outside the session's workspace is not refused by
// name: refusing would tell the session where that worktree is. The filter
// keeps its spelling and matches nothing.
func TestAbsolutePathFilterInAWorktreeOutsideTheSessionShowsNothing(t *testing.T) {
	stack := newViewStackWithSibling(t)
	for _, tool := range absolutePathTools(stack.srv) {
		for kind, path := range map[string]string{"file": filepath.Join(stack.worktreeRoot, "keep.go"), "root": stack.worktreeRoot} {
			t.Run(tool.name+"/"+kind, func(t *testing.T) {
				res, err := stack.callHandler(t, stack.otherRoot, tool.name,
					cloneArgsWith(tool.args, map[string]any{"path": path, "format": "json"}), tool.handler)
				require.NoError(t, err)
				text := viewResultText(t, res)
				require.False(t, res.IsError, text)
				require.NotContains(t, text, string(graphview.CodeSelectorConflict))
				require.NotContains(t, text, worktreeViewHint(stack.worktreeRoot))
				require.NotContains(t, text, "repo/keep.go")
			})
		}
	}
}

// A catalog fault loses only the checkout match: an absolute path still maps
// to its tracked repository, and a path in the primary checkout is still
// refused from a worktree view, as neither needs the catalog.
func TestAbsolutePathFilterSurvivesACatalogFault(t *testing.T) {
	stack := newViewStackWithSibling(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := filepath.Join(stack.repoRoot, "keep.go")
	_, _, err := stack.srv.checkoutForAbsoluteFilter(ctx, path, false)
	require.Error(t, err, "a cancelled context must fail the catalog lookup")

	paths := []string{path, "/pkg/sub"}
	repos, err := stack.srv.mapAbsolutePathFilters(ctx, viewPathRoot{}, paths)
	require.NoError(t, err)
	require.Equal(t, []string{"repo"}, repos)
	require.Equal(t, []string{"repo/keep.go", "/pkg/sub"}, paths)

	_, err = stack.srv.mapAbsolutePathFilters(ctx, viewPathRoot{root: stack.worktreeRoot, repoPrefix: "repo"}, []string{path})
	require.ErrorContains(t, err, fmt.Sprintf(`view:{kind:"base",graph_id:%q}`, stack.graphID))
}

func TestAbsolutePathFilterInThePrimaryNamesItsGraphFromAWorktree(t *testing.T) {
	stack := newViewStackWithSibling(t)
	call := func(t *testing.T, tool absolutePathTool, path string, extra map[string]any) (bool, string) {
		t.Helper()
		args := cloneArgsWith(tool.args, map[string]any{"path": path, "format": "json"})
		res, err := stack.callHandler(t, stack.worktreeRoot, tool.name, cloneArgsWith(args, extra), tool.handler)
		require.NoError(t, err)
		return res.IsError, viewResultText(t, res)
	}
	for _, tool := range absolutePathTools(stack.srv) {
		for name, path := range map[string]string{
			"file": filepath.Join(stack.repoRoot, "keep.go"),
			"root": stack.repoRoot,
		} {
			t.Run(tool.name+"/"+name, func(t *testing.T) {
				refused, text := call(t, tool, path, nil)
				require.True(t, refused, text)
				require.Contains(t, text, string(graphview.CodeSelectorConflict))
				require.Contains(t, text, fmt.Sprintf(`view:{kind:"base",graph_id:%q}`, stack.graphID))

				refused, text = call(t, tool, path, map[string]any{
					viewArgName: map[string]any{"kind": "base", "graph_id": stack.graphID},
				})
				require.False(t, refused, text)
				require.Contains(t, text, "repo/keep.go")
			})
		}
	}

	// A pending worktree graph is answered from the primary, so nothing is refused.
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	for _, tool := range absolutePathTools(stack.srv) {
		t.Run(tool.name+"/pending worktree graph", func(t *testing.T) {
			refused, text := call(t, tool, filepath.Join(stack.repoRoot, "keep.go"), nil)
			require.False(t, refused, text)
			require.Contains(t, text, "repo/keep.go")
		})
	}
}

func TestAbsolutePathFilterInItsOwnWorktreeIgnoresLetterCase(t *testing.T) {
	prior := pathkey.CaseInsensitivePaths
	pathkey.CaseInsensitivePaths = true
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = prior })
	stack := newViewStackWithSibling(t)
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"keep.go": "package repo\n\nfunc Keeper() {}\n",
		"edit.go": "package repo\n\nfunc New() {}\n",
	})
	nodes := []*graph.Node{
		viewFileNode("repo/keep.go", 3),
		viewRepoNode("repo/keep.go::Keeper", "Keeper", graph.KindFunction, "repo/keep.go", 3),
	}
	for _, node := range nodes {
		node.WorkspaceID = "main-ws"
	}
	publishWorktreeDirtyLayer(t, stack, "dirty-letter-case", nodes, []*graph.Edge{
		{From: "repo/keep.go", To: "repo/keep.go::Keeper", Kind: graph.EdgeContains, FilePath: "repo/keep.go", Line: 3},
	}, []string{"repo/keep.go"})
	variant := filepath.Join(filepath.Dir(stack.worktreeRoot), "WT")
	for _, tool := range absolutePathTools(stack.srv) {
		for selection, extra := range map[string]map[string]any{
			"without a view": nil,
			"named view":     {viewArgName: map[string]any{"kind": "worktree", "path": stack.worktreeRoot}},
		} {
			call := func(t *testing.T, path string) *mcplib.CallToolResult {
				t.Helper()
				args := cloneArgsWith(tool.args, map[string]any{"path": path, "format": "json"})
				res, err := stack.callHandler(t, stack.worktreeRoot, tool.name, cloneArgsWith(args, extra), tool.handler)
				require.NoError(t, err)
				return res
			}
			for file, found := range map[string]bool{"keep.go": true, "edit.go": false} {
				t.Run(tool.name+"/"+selection+"/"+file, func(t *testing.T) {
					res := call(t, filepath.Join(variant, file))
					text := viewResultText(t, res)
					require.False(t, res.IsError, text)
					fields := unmarshalResult(t, res)
					delete(fields, "freshness") // lists every file of the view's layers
					require.Equal(t, found, strings.Contains(fmt.Sprint(fields), "keep.go"), text)
				})
			}
			t.Run(tool.name+"/"+selection+"/root", func(t *testing.T) {
				require.Equal(t, viewResultText(t, call(t, stack.worktreeRoot)), viewResultText(t, call(t, variant)))
			})
		}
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
