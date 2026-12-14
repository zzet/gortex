package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// broadCWDServer returns an isolation server whose fake home directory holds
// repo-a, with repo-b tracked outside it.
func broadCWDServer(t *testing.T) (srv *Server, home, repoA, prefixA, prefixB string) {
	t.Helper()
	srv, repoA, repoB := newIsolationServer(t)
	home = filepath.Dir(repoA)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on Windows
	require.NotEmpty(t, indexer.UnsafeIndexRootReason(home))
	prefixA = srv.resolveRepoPrefix(repoA)
	prefixB = srv.resolveRepoPrefix(repoB)
	require.NotEmpty(t, prefixA)
	require.NotEmpty(t, prefixB)
	return srv, home, repoA, prefixA, prefixB
}

func TestBroadCWDRepoRoot(t *testing.T) {
	srv, home, repoA, prefixA, prefixB := broadCWDServer(t)
	rootA, ok := srv.multiIndexer.RepoRoot(prefixA)
	require.True(t, ok)

	served := map[string]struct {
		name string
		args map[string]any
	}{
		"name":              {"search_symbols", map[string]any{"repo": prefixA}},
		"absolute root":     {"search_symbols", map[string]any{"repo": repoA}},
		"file inside":       {"search_symbols", map[string]any{"repo": filepath.Join(repoA, "main.go")}},
		"facade target":     {"search", map[string]any{"query": "x", "target": map[string]any{"repo": prefixA}}},
		"facade container":  {"search", map[string]any{"query": "x", "arguments": map[string]any{"repo": prefixA}}},
		"facade options":    {"search", map[string]any{"operation": "symbols", "query": "x", "options": map[string]any{"repo": prefixA}}},
		"agreeing spelling": {"search_symbols", map[string]any{"repo": prefixA, "target": map[string]any{"repo": repoA}}},
	}
	for label, call := range served {
		root, ok := srv.BroadCWDRepoRoot(home, call.name, call.args)
		require.True(t, ok, label)
		assert.Equal(t, rootA, root, label)
	}

	refused := map[string]struct {
		name string
		args map[string]any
	}{
		"no selector":           {"search_symbols", map[string]any{"query": "x"}},
		"every repository":      {"search_symbols", map[string]any{"repo": "*"}},
		"outside the cwd":       {"search_symbols", map[string]any{"repo": prefixB}},
		"relative path":         {"search_symbols", map[string]any{"repo": filepath.Join(filepath.Base(repoA), "main.go")}},
		"unknown":               {"search_symbols", map[string]any{"repo": "no-such-repo"}},
		"not a string":          {"search_symbols", map[string]any{"repo": 7}},
		"conflicting selectors": {"search_symbols", map[string]any{"repo": prefixA, "target": map[string]any{"repo": prefixB}}},
		"track":                 {"track_repository", map[string]any{"path": home, "repo": prefixA}},
		"index":                 {"index_repository", map[string]any{"path": home, "repo": prefixA}},
		"facade track":          {"workspace_admin", map[string]any{"operation": "track", "path": home, "repo": prefixA}},
		"facade index":          {"workspace_admin", map[string]any{"operation": "index", "path": home, "repo": prefixA}},
	}
	for label, call := range refused {
		_, ok := srv.BroadCWDRepoRoot(home, call.name, call.args)
		assert.False(t, ok, label)
	}
}

func TestBroadCWDCatalogCall(t *testing.T) {
	srv, _, _, _, _ := broadCWDServer(t)
	for _, call := range []struct {
		name string
		args map[string]any
		want bool
	}{
		{"workspace", map[string]any{"operation": "repos"}, true},
		{"workspace", map[string]any{"operation": "info"}, true},
		{"workspace", map[string]any{"operation": "checkouts"}, true},
		{"list_repos", nil, true},
		{"workspace_info", nil, true},
		{"list_checkouts", nil, true},
		{"capabilities", nil, true},
		{"workspace", map[string]any{"operation": "graph"}, false},
		{"workspace", map[string]any{"operation": "index"}, false},
		{"workspace_admin", map[string]any{"operation": "track"}, false},
		{"track_repository", nil, false},
		{"search", map[string]any{"query": "x"}, false},
	} {
		assert.Equal(t, call.want, srv.BroadCWDCatalogCall(call.name, call.args), "%s %v", call.name, call.args)
	}
}

// The catalog lists only the repositories under the broad directory, while
// the session binding itself stays fail-closed.
func TestBroadCWDCatalogListsReposUnderTheDirectory(t *testing.T) {
	srv, home, repoA, prefixA, prefixB := broadCWDServer(t)
	ctx := sessionCtx("s-broad", home)

	repos := srv.buildListReposPayload(ctx)
	assert.Equal(t, "broad_cwd", repos["mode"])
	assert.Equal(t, []string{prefixA}, repos["repos"])
	assert.Contains(t, repos["hint"], "`repo`")

	info := srv.buildWorkspaceInfoPayload(ctx)
	assert.Equal(t, "broad_cwd", info["mode"])
	assert.Equal(t, "repo", info["isolation_bounds"])
	members, ok := info["members"].([]map[string]string)
	require.True(t, ok)
	require.Len(t, members, 1)
	assert.Equal(t, prefixA, members[0]["name"])
	assert.NotEqual(t, prefixB, members[0]["name"])

	ws, _, bound := srv.sessionScope(ctx)
	require.True(t, bound)
	assert.Contains(t, ws, unresolvedWorkspacePrefix, "a broad directory never binds the repositories below it")
	assert.Empty(t, srv.sessionRepoCeiling(ctx))

	// A session inside a repository keeps its ordinary workspace answer.
	inRepo := srv.buildListReposPayload(sessionCtx("s-in-repo", repoA))
	assert.Equal(t, "workspace", inRepo["mode"])
	assert.Equal(t, "alpha", inRepo["workspace"])
}

func TestCheckoutAdmissionInstructionsUnsafeCWDNamesRepos(t *testing.T) {
	err := &UnsafeCWDAdmissionError{Path: "/home/test", Reason: "path is the user's home directory", Repos: []string{"alpha", "beta"}}
	instructions := CheckoutAdmissionInstructions("/home/test", err, "base")
	require.Contains(t, instructions, "cwd_too_broad")
	require.Contains(t, instructions, "`repo`")
	require.Contains(t, instructions, "alpha, beta")
	require.Contains(t, instructions, "Start the session in a repository")
	require.NotContains(t, instructions, "Retry after discovery")
}
