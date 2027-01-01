//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestScopeStore_PersistsRoundTrip(t *testing.T) {
	path := filepath.Join(tempSidecarDir(t), "scopes.json")
	st := newScopeStore(path, nil)
	require.NoError(t, st.put(SavedScope{Name: "backend", Description: "be", Repos: []string{"api", "core"}}))

	// A fresh store over the same file sees the persisted scope.
	got, ok := newScopeStore(path, nil).get("backend")
	require.True(t, ok, "a saved scope must survive a store reload")
	require.Equal(t, []string{"api", "core"}, got.Repos)

	removed, err := st.remove("backend")
	require.NoError(t, err)
	require.True(t, removed)
	_, stillThere := newScopeStore(path, nil).get("backend")
	require.False(t, stillThere, "a removed scope must not survive a reload")
}

// TestSavedScope_FiltersSearchResults drives save_scope + a scoped
// search_symbols end-to-end and confirms the scope confines results.
func TestSavedScope_FiltersSearchResults(t *testing.T) {
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(tempSidecarDir(t), "scopes.json"))
	srv, _, _ := newIsolationServer(t)
	ctx := context.Background() // unbound session — the scope is the only filter

	saveReq := mcplib.CallToolRequest{}
	saveReq.Params.Name = "save_scope"
	saveReq.Params.Arguments = map[string]any{"name": "alpha-only", "repos": "repo-a"}
	saveRes, err := srv.handleSaveScope(ctx, saveReq)
	require.NoError(t, err)
	require.False(t, saveRes.IsError, "save_scope must succeed")

	resp := scopedSearch(t, srv, ctx, "Thing", "alpha-only")
	ids := resultIDs(resp)
	require.NotEmpty(t, ids, "the scoped search should still find repo-a symbols")
	for _, id := range ids {
		require.NotContainsf(t, id, "repo-b", "scoped search leaked a repo-b result: %s", id)
	}
	require.Contains(t, strings.Join(ids, " "), "AlphaThing")
}

// TestSaveScope_BracePathsStoredExpanded verifies the brace-aware split
// in save_scope: commas inside a group or bracket class are not entry
// separators, brace alternatives are expanded once at save time (so
// stored paths are plain spellings), and a malformed group refuses.
func TestSaveScope_BracePathsStoredExpanded(t *testing.T) {
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(tempSidecarDir(t), "scopes.json"))
	srv, _, _ := newIsolationServer(t)
	ctx := context.Background()

	save := func(name, paths string) *mcplib.CallToolResult {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "save_scope"
		req.Params.Arguments = map[string]any{"name": name, "repos": "repo-a", "paths": paths}
		res, err := srv.handleSaveScope(ctx, req)
		require.NoError(t, err)
		return res
	}

	res := save("grouped", "src/{api,web},docs/[a,b]")
	require.False(t, res.IsError)
	sc, ok := srv.lookupScope("grouped")
	require.True(t, ok)
	require.Equal(t, []string{"docs/[a,b]", "src/api", "src/web"}, sc.Paths)

	res = save("broken", "src/{api,{web}}")
	require.True(t, res.IsError)
	_, ok = srv.lookupScope("broken")
	require.False(t, ok, "a refused save must not persist a scope")
}

func TestSavedScope_UnknownScopeErrors(t *testing.T) {
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(tempSidecarDir(t), "scopes.json"))
	srv, _, _ := newIsolationServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	req.Params.Arguments = map[string]any{"query": "Thing", "scope": "no-such-scope"}
	res, err := srv.handleSearchSymbols(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsError, "an unknown scope must surface an error")
}

func scopedSearch(t *testing.T, srv *Server, ctx context.Context, query, scope string) map[string]any {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	req.Params.Arguments = map[string]any{"query": query, "scope": scope}
	res, err := srv.handleSearchSymbols(ctx, req)
	require.NoError(t, err)
	require.Falsef(t, res.IsError, "scoped search %q errored", query)
	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	return resp
}

func TestSavedScope_RefusesReservedGitDiffNames(t *testing.T) {
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(tempSidecarDir(t), "scopes.json"))
	srv, _, _ := newIsolationServer(t)
	ctx := context.Background()

	for _, reserved := range []string{"unstaged", "staged", "all", "compare"} {
		t.Run(reserved, func(t *testing.T) {
			req := mcplib.CallToolRequest{}
			req.Params.Name = "save_scope"
			req.Params.Arguments = map[string]any{"name": reserved, "repos": "repo-a"}
			res, err := srv.handleSaveScope(ctx, req)
			require.NoError(t, err)
			require.True(t, res.IsError, "save_scope must refuse reserved name %q", reserved)
			msg := res.Content[0].(mcplib.TextContent).Text
			for _, name := range []string{"unstaged", "staged", "all", "compare"} {
				require.Contains(t, msg, name)
			}
			_, persisted := srv.scopeStoreOrInit().get(reserved)
			require.False(t, persisted, "reserved name %q must not be persisted", reserved)
		})
	}
}
