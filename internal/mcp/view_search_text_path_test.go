//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// requireOnlyTextMatch pins an answer that holds one match and all of them.
func requireOnlyTextMatch(t *testing.T, res *mcplib.CallToolResult, path string) {
	t.Helper()
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{path}, searchTextMatchPaths(t, res))
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, res)), &out))
	require.NotContains(t, out, "_truncated_by_limit", "the folder holds no other match")
}

type textQuery struct {
	text   string
	regexp bool
}

// TestSearchTextInWorktreeAppliesPathBeforeLimit: matches in another folder
// must not use up the limit of a search in one folder (#2897).
func TestSearchTextInWorktreeAppliesPathBeforeLimit(t *testing.T) {
	stack := newWorktreeSearchStack(t)
	previous := stack.dirtyGeneration(t)
	require.NoError(t, os.Mkdir(filepath.Join(stack.worktree, "a"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(stack.worktree, "z"), 0o755))
	refWriteFiles(t, stack.worktree, map[string]string{
		"a/many.go": "package a\n\n// zephyr-marker\n// zephyr-marker\n// zephyr-marker\n",
		"z/one.go":  "package z\n\n// zephyr-marker\n",
	})
	stack.awaitDirtyGenerationAfter(t, previous)

	ctx := WithSessionCWD(WithSessionID(context.Background(), wtSearchSession), stack.worktree)
	for _, query := range []textQuery{{text: "zephyr-marker"}, {text: "zephyr-[a-z]+", regexp: true}} {
		for _, path := range []string{"z", "./z/", "repo/z", "*/on?.go", "repo/**/one.go"} {
			t.Run(query.text+" in "+path, func(t *testing.T) {
				req := newSearchTextRequest(query.text)
				req.Params.Arguments = map[string]any{
					"query": query.text, "regexp": query.regexp, "path": path, "limit": 2,
				}
				res, err := stack.srv.wrapToolHandler(stack.srv.handleSearchText)(ctx, req)
				require.NoError(t, err)
				requireOnlyTextMatch(t, res, "repo/z/one.go")
			})
		}
	}
}

// TestSearchTextInBaseViewAppliesPathBeforeLimit is the same for a view of the
// indexed graph of one repository. edit.go comes first there and has at least
// limit matches of both queries.
func TestSearchTextInBaseViewAppliesPathBeforeLimit(t *testing.T) {
	stack := newViewStack(t)
	for _, path := range []string{"keep.go", "repo/keep.go"} {
		search := func(t *testing.T, args map[string]any) *mcplib.CallToolResult {
			t.Helper()
			args["path"] = path
			res, err := stack.callHandler(t, filepath.Dir(stack.repoRoot), "search_text",
				baseSelectorArgs(stack.graphID, args), stack.srv.handleSearchText)
			require.NoError(t, err)
			return res
		}
		t.Run("text in "+path, func(t *testing.T) {
			res := search(t, map[string]any{"query": "func ", "limit": 1})
			require.False(t, res.IsError, viewResultText(t, res))
			require.Equal(t, []string{"repo/keep.go"}, searchTextMatchPaths(t, res))
		})
		t.Run("regexp in "+path, func(t *testing.T) {
			requireOnlyTextMatch(t, search(t, map[string]any{"query": "package|Old", "regexp": true, "limit": 2}), "repo/keep.go")
		})
	}
}
