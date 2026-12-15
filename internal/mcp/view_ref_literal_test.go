package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
)

func TestRefLiteralSearch(t *testing.T) {
	stack := newRefStack(t)
	const ref = "refs/remotes/origin/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	stack.dirty(t, "added.go", "package repo\nfunc LocalOnly() {}\n")

	for _, tc := range []struct {
		query, filter string
		paths         []string
	}{
		{"func Fresh", "", []string{"repo/added.go"}},
		{"func Old", "", nil},
		{"LocalOnly", "", nil},
		{"func ", "edit.go", []string{"repo/edit.go"}},
		{"func ", "repo/keep.go", []string{"repo/keep.go"}},
		{"func ", "edit", nil},
	} {
		t.Run(tc.query+tc.filter, func(t *testing.T) {
			res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
				map[string]any{"query": tc.query, "path": tc.filter, "limit": 1}, stack.srv.handleSearchText)
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			require.ElementsMatch(t, tc.paths, searchTextMatchPaths(t, res))
			answer := refResultObject(t, res)
			rider := resultFreshness(t, res)
			require.Equal(t, true, rider["exact"])
			require.Equal(t, stack.featureCommit, rider["resolved_commit"])
			require.Equal(t, false, answer["symbols_enriched"])
			require.Equal(t, len(tc.paths) == 1, answer["incomplete"])
			if len(tc.paths) == 1 {
				require.Equal(t, false, answer["count_is_exact"])
			}
		})
	}
}

func TestRefLiteralSearchPreservesScopeAndRedaction(t *testing.T) {
	stack := newRefStack(t)
	refWriteFiles(t, stack.repo, map[string]string{
		"note.yaml": "title: publicmarker\npassword: |\n  SyntheticFixture1\n",
		"data.go":   "package repo\n// binarymarker\x00\n",
	})
	refGit(t, stack.repo, "add", "-A")
	refGit(t, stack.repo, "commit", "-m", "committed config")
	const ref = "refs/heads/main"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)
	stack.dirty(t, "note.yaml", "title: working-copy\n")
	for _, tc := range []struct {
		query string
		count int
	}{
		{"publicmarker", 1},
		{"SyntheticFixture1", 0},
		{"binarymarker", 0},
		{"working-copy", 0},
	} {
		res, err := stack.call(t, "search_text", refSelector("git_ref", ref),
			map[string]any{"query": tc.query}, stack.srv.handleSearchText)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		require.Len(t, searchTextMatchPaths(t, res), tc.count, tc.query)
	}
}

func TestRefLiteralSearchThroughFacade(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	stack := newRefStack(t)
	const ref = "refs/remotes/origin/feature"
	stack.awaitRefViewReady(t, graphview.SelectorGitRef, ref)

	view := refSelector("git_ref", ref)
	view["graph_id"] = stack.graphID
	res, err := stack.call(t, "search", view, map[string]any{
		"operation": "text", "query": "func New",
	}, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		return stack.srv.handleFacade(ctx, "search", req)
	})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/edit.go"}, searchTextMatchPaths(t, res))
}
