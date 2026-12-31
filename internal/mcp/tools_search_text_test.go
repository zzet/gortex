//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/search/trigram"
)

func TestSearchText(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package app\n\nfunc Alpha() {}\n\nfunc Beta() { Alpha() }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.go"),
		[]byte("package app\n\nfunc Gamma() {}\n"), 0o644))

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

	decode := func(res *mcplib.CallToolResult) struct {
		Matches []searchTextMatch `json:"matches"`
		Count   int               `json:"count"`
	} {
		require.False(t, res.IsError)
		var out struct {
			Matches []searchTextMatch `json:"matches"`
			Count   int               `json:"count"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
		return out
	}

	// A literal present in exactly one file.
	resp := decode(callTool(t, srv, "search_text", map[string]any{"query": "func Beta"}))
	require.Equal(t, 1, resp.Count)
	require.Equal(t, "main.go", resp.Matches[0].Path)
	require.Equal(t, 5, resp.Matches[0].Line)

	// A literal present nowhere.
	none := decode(callTool(t, srv, "search_text", map[string]any{"query": "zzz_absent_literal"}))
	require.Equal(t, 0, none.Count)

	// The limit argument caps the result set.
	limited := decode(callTool(t, srv, "search_text",
		map[string]any{"query": "package app", "limit": 1}))
	require.Equal(t, 1, limited.Count)

	// An empty query is a tool error.
	bad := callTool(t, srv, "search_text", map[string]any{})
	require.True(t, bad.IsError)
}

// TestSearchText_EnclosingSymbol confirms each literal hit is
// decorated with the graph symbol that encloses the matching line.
func TestSearchText_EnclosingSymbol(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package app\n\nfunc Alpha() {\n\tprintln(\"needle_here\")\n}\n"), 0o644))

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

	res := callTool(t, srv, "search_text", map[string]any{"query": "needle_here"})
	require.False(t, res.IsError)
	var out struct {
		Matches []struct {
			Path       string `json:"path"`
			Line       int    `json:"line"`
			SymbolID   string `json:"symbol_id"`
			SymbolName string `json:"symbol_name"`
		} `json:"matches"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
	require.Len(t, out.Matches, 1)
	require.Equal(t, "Alpha", out.Matches[0].SymbolName,
		"the literal lands inside func Alpha -- search_text should report it as the enclosing symbol")
	require.NotEmpty(t, out.Matches[0].SymbolID)
}

// TestSearchText_PathScoping confirms the path argument confines the
// literal-search hits to the named sub-path.
func TestSearchText_PathScoping(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "services", "billing"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "services", "auth"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "services", "billing", "b.go"),
		[]byte("package billing\n\n// shared_marker here\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "services", "auth", "a.go"),
		[]byte("package auth\n\n// shared_marker here\n"), 0o644))

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

	// Without a path filter both files match.
	all := callTool(t, srv, "search_text", map[string]any{"query": "shared_marker"})
	require.False(t, all.IsError)
	var allOut struct {
		Matches []struct {
			Path string `json:"path"`
		} `json:"matches"`
	}
	require.NoError(t, json.Unmarshal([]byte(all.Content[0].(mcplib.TextContent).Text), &allOut))
	require.Len(t, allOut.Matches, 2)

	// With a path filter only the billing file matches.
	scoped := callTool(t, srv, "search_text",
		map[string]any{"query": "shared_marker", "path": "services/billing"})
	require.False(t, scoped.IsError)
	var scopedOut struct {
		Matches []struct {
			Path string `json:"path"`
		} `json:"matches"`
	}
	require.NoError(t, json.Unmarshal([]byte(scoped.Content[0].(mcplib.TextContent).Text), &scopedOut))
	require.Len(t, scopedOut.Matches, 1)
	require.Contains(t, scopedOut.Matches[0].Path, "services/billing")
}

// TestSearchText_BracePathScoping confirms flat brace alternatives in the
// path argument confine actual search_text hits — multiple groups,
// mixed comma lists, and before the limit — while a nested group is a
// tool error rather than an empty page.
func TestSearchText_BracePathScoping(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{
		"src/api/a.go", "src/api/b.go", "src/api/c.go",
		"src/web/a.go", "src/web/b.go", "src/other/a.go",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)),
			[]byte("package x\n\n// shared_marker here\n"), 0o644))
	}

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

	matchPaths := func(args map[string]any) []string {
		res := callTool(t, srv, "search_text", args)
		require.False(t, res.IsError)
		return searchTextMatchPaths(t, res)
	}

	// Two groups: directories x file stems. c.go and other/ stay out.
	got := matchPaths(map[string]any{"query": "shared_marker", "path": "src/{api,web}/{a,b}.go"})
	require.ElementsMatch(t, []string{"src/api/a.go", "src/api/b.go", "src/web/a.go", "src/web/b.go"}, got)

	// Mixed comma list: the brace entry unions with a plain entry.
	got = matchPaths(map[string]any{"query": "shared_marker", "path": "src/{api,web}/a.go,src/other/a.go"})
	require.ElementsMatch(t, []string{"src/api/a.go", "src/web/a.go", "src/other/a.go"}, got)

	// Expansion precedes the limit, so a page of one is filled from the
	// expanded set.
	got = matchPaths(map[string]any{"query": "shared_marker", "path": "src/{api,web}/a.go", "limit": 1})
	require.Len(t, got, 1)
	require.Contains(t, []string{"src/api/a.go", "src/web/a.go"}, got[0])

	bad := callTool(t, srv, "search_text", map[string]any{"query": "shared_marker", "path": "src/{api,{web}}/a.go"})
	require.True(t, bad.IsError)
}

// TestSearchText_MultiRepoFanout pins the multi-repo path: when the
// server holds a MultiIndexer, search_text must fan out across every
// tracked per-repo trigram searcher and re-prefix match paths so
// downstream tools (resolveGraphPath, path filters) see the same
// repo-prefixed shape graph nodes use. Before the fix, the handler
// only consulted s.indexer.GrepText — which in multi-repo mode has no
// rootPath and silently returned an empty result for every query.
func TestSearchText_MultiRepoFanout(t *testing.T) {
	repoA := setupMiniRepoNamed(t, "alpha", "package alpha\n\n// unique_alpha_marker\nfunc A() {}\n")
	repoB := setupMiniRepoNamed(t, "beta", "package beta\n\n// unique_beta_marker\nfunc B() {}\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "alpha"},
			{Path: repoB, Name: "beta"},
		},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)
	require.True(t, mi.IsMultiRepo())

	eng := query.NewEngine(g)
	singleton := indexer.New(g, reg, config.IndexConfig{}, zap.NewNop())
	srv := NewServer(eng, g, singleton, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})

	// Each repo's unique marker must surface, prefixed with the repo name.
	alpha := callTool(t, srv, "search_text", map[string]any{"query": "unique_alpha_marker"})
	require.False(t, alpha.IsError)
	var alphaOut struct {
		Matches []searchTextMatch `json:"matches"`
		Count   int               `json:"count"`
	}
	require.NoError(t, json.Unmarshal([]byte(alpha.Content[0].(mcplib.TextContent).Text), &alphaOut))
	require.Equal(t, 1, alphaOut.Count, "alpha marker must surface; pre-fix it returned 0")
	require.True(t, strings.HasPrefix(alphaOut.Matches[0].Path, "alpha/"),
		"match path must be repo-prefixed, got %q", alphaOut.Matches[0].Path)

	beta := callTool(t, srv, "search_text", map[string]any{"query": "unique_beta_marker"})
	require.False(t, beta.IsError)
	var betaOut struct {
		Matches []searchTextMatch `json:"matches"`
		Count   int               `json:"count"`
	}
	require.NoError(t, json.Unmarshal([]byte(beta.Content[0].(mcplib.TextContent).Text), &betaOut))
	require.Equal(t, 1, betaOut.Count)
	require.True(t, strings.HasPrefix(betaOut.Matches[0].Path, "beta/"))
}

func TestSearchText_MultiRepoScopedGrepDoesNotLetOutOfScopeRepoConsumeLimit(t *testing.T) {
	repoA := setupSearchTextWorkspaceRepo(t, "alpha", "shared",
		"package alpha\n\n// shared_scope_marker alpha one\n// shared_scope_marker alpha two\nfunc A() {}\n")
	repoB := setupSearchTextWorkspaceRepo(t, "beta", "shared",
		"package beta\n\n// shared_scope_marker beta\nfunc B() {}\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "alpha", Project: "backend"},
			{Path: repoB, Name: "beta", Project: "backend"},
		},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)

	eng := query.NewEngine(g)
	flagOn := true
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager:       cm,
		MultiIndexer:        mi,
		ScopeIntentDefaults: &flagOn,
	})

	req := makeReq("search_text", map[string]any{"query": "shared_scope_marker", "limit": 1})
	res, err := srv.handleSearchText(sessionCtx("s-beta", repoB), req)
	require.NoError(t, err)
	require.False(t, res.IsError)

	var out struct {
		Matches []searchTextMatch `json:"matches"`
		Count   int               `json:"count"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
	require.Equal(t, 1, out.Count)
	require.Len(t, out.Matches, 1)
	require.True(t, strings.HasPrefix(out.Matches[0].Path, "beta/"),
		"out-of-scope alpha matches must not consume the limit before beta is searched, got %q", out.Matches[0].Path)
	require.NotNil(t, res.Meta)
	require.Equal(t, "repo:beta", res.Meta.AdditionalFields["scope_applied"])
}

// TestFilterTextMatchesByResolvedScope_FailsClosed pins the fail-CLOSED
// contract of the scope-narrowing filter. Before the fix it FAILED OPEN:
// a match whose enclosing-node lookup returned nil was kept even under an
// active narrowing — a latent cross-scope leak. Now, under active
// narrowing, a match that cannot be positively attributed to an in-scope
// graph node is dropped; with NO narrowing active the filter passes every
// match through untouched.
func TestFilterTextMatchesByResolvedScope_FailsClosed(t *testing.T) {
	repoA := setupSearchTextWorkspaceRepo(t, "alpha", "shared",
		"package alpha\n\n// marker\nfunc A() {}\n")
	repoB := setupSearchTextWorkspaceRepo(t, "beta", "shared",
		"package beta\n\n// marker\nfunc B() {}\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "alpha", Project: "backend"},
			{Path: repoB, Name: "beta", Project: "backend"},
		},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)

	eng := query.NewEngine(g)
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})

	// Fixture invariants: the real beta file node is keyed by its
	// repo-prefixed path (so a match positively attributes to it); a ghost
	// path under beta maps to NO node at all.
	require.NotNil(t, g.GetNode("beta/main.go"), "fixture invariant: beta file node must exist")
	require.Nil(t, g.GetNode("beta/ghost.go"), "fixture invariant: ghost path must map to no node")

	realMatch := trigram.Match{Path: "beta/main.go", Line: 3, Text: "// marker"}
	ghostMatch := trigram.Match{Path: "beta/ghost.go", Line: 1, Text: "// marker"}
	in := []trigram.Match{realMatch, ghostMatch}

	// Active narrowing (workspace ceiling + repo allow-set): the
	// unattributable ghost match is dropped; the node-backed real match
	// survives.
	narrowed := srv.filterTextMatchesByResolvedScope(context.Background(), in, ResolvedScope{
		WorkspaceID: "shared",
		RepoAllow:   map[string]bool{"beta": true},
	})
	gotPaths := make([]string, 0, len(narrowed))
	for _, m := range narrowed {
		gotPaths = append(gotPaths, m.Path)
	}
	require.Contains(t, gotPaths, "beta/main.go", "a node-backed in-scope match must survive narrowing")
	require.NotContains(t, gotPaths, "beta/ghost.go",
		"FAIL-CLOSED: under active narrowing a match that maps to no graph node must be dropped")

	// No narrowing active: pass-through unchanged — the ghost match is kept
	// (exactly the legacy behaviour the early-return preserves).
	passthrough := srv.filterTextMatchesByResolvedScope(context.Background(), in, ResolvedScope{})
	require.Len(t, passthrough, len(in),
		"with no narrowing active the filter must pass every match through untouched")
}

// TestGetFileSummary_MultiRepoRelativePath pins the multi-repo path
// normalisation: get_file_summary (and get_editing_context, which shares
// graphRelPath) must accept a repo-relative path and resolve it to the
// owning repo's prefixed nodes. Before the fix the raw repo-relative path
// missed the prefixed graph nodes and the tool returned file_not_indexed.
func TestGetFileSummary_MultiRepoRelativePath(t *testing.T) {
	mkRepo := func(name, rel, body string) string {
		dir := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o644))
		return dir
	}
	repoA := mkRepo("alpha", "svc/a.go", "package svc\n\nfunc AlphaHandler() {}\n")
	repoB := mkRepo("beta", "other/b.go", "package other\n\nfunc BetaHandler() {}\n")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: repoA, Name: "alpha"},
		{Path: repoB, Name: "beta"},
	}}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)
	require.True(t, mi.IsMultiRepo())

	eng := query.NewEngine(g)
	singleton := indexer.New(g, reg, config.IndexConfig{}, zap.NewNop())
	srv := NewServer(eng, g, singleton, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})

	// A repo-relative path unique to one repo anchors to that repo's prefix,
	// spelled the way node IDs are: forward slashes throughout, on every
	// platform.
	require.Equal(t, "alpha/svc/a.go", srv.graphRelPath(context.Background(), "svc/a.go"))

	// get_file_summary with the repo-relative path now finds the symbols
	// rather than returning a file_not_indexed miss.
	res := callTool(t, srv, "get_file_summary", map[string]any{"path": "svc/a.go"})
	require.False(t, res.IsError, "repo-relative path must resolve in multi-repo mode")
	require.Contains(t, res.Content[0].(mcplib.TextContent).Text, "AlphaHandler")

	// An already-prefixed path keeps working (idempotent normalisation).
	require.Equal(t, "beta/other/b.go", srv.graphRelPath(context.Background(), "beta/other/b.go"))
}

func TestSearchPaths_RepoPrefixed(t *testing.T) {
	repos := []string{"gortex", "other"}
	shared := compileSearchPaths([]string{"internal/mcp"}, repos)
	require.True(t, shared.match("gortex", "internal/mcp/tools_fileops.go"))
	require.True(t, shared.match("other", "internal/mcp/x.go"))
	require.False(t, shared.match("gortex", "internal/search/trigram/trigram.go"))
	qualified := compileSearchPaths([]string{"gortex/internal/mcp"}, repos)
	require.True(t, qualified.match("gortex", "internal/mcp/tools_fileops.go"))
	require.False(t, qualified.match("other", "internal/mcp/x.go"))
	require.False(t, compileSearchPaths([]string{"internal/mc"}, repos).match("gortex", "internal/mcp/x.go"))
	require.True(t, compileSearchPaths([]string{"internal/mcp"}, nil).match("", "internal/mcp/x.go"))
}

// setupMiniRepoNamed mirrors setupMiniRepo but lets the caller supply
// the main.go body so each repo carries a distinct literal the search
// can latch onto.
func setupMiniRepoNamed(t *testing.T, name, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(body), 0o644))
	return dir
}

func setupSearchTextWorkspaceRepo(t *testing.T, name, workspace, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"),
		[]byte("workspace: "+workspace+"\nproject: backend\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(body), 0o644))
	return dir
}

// TestSearchText_Regexp covers the regexp mode: the same query runs
// through the trigram backbone as a compiled regular expression, an
// alternation matches multiple sites a literal never would, and a bad
// pattern surfaces as a tool error rather than zero hits.
func TestSearchText_Regexp(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package app\n\nfunc HandleAlpha() {}\n\nfunc HandleBeta() {}\n\nfunc Other() {}\n"), 0o644))

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

	decode := func(res *mcplib.CallToolResult) int {
		require.False(t, res.IsError)
		var out struct {
			Count int `json:"count"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
		return out.Count
	}

	// The alternation matches both Handle* funcs but not Other.
	got := decode(callTool(t, srv, "search_text",
		map[string]any{"query": "func Handle(Alpha|Beta)", "regexp": true}))
	require.Equal(t, 2, got)

	// The same string as a literal matches nothing.
	lit := decode(callTool(t, srv, "search_text",
		map[string]any{"query": "func Handle(Alpha|Beta)"}))
	require.Equal(t, 0, lit)

	// An invalid pattern is a tool error, not a silent empty result.
	bad := callTool(t, srv, "search_text",
		map[string]any{"query": "func Handle(", "regexp": true})
	require.True(t, bad.IsError)
}

func TestSearchTextSavedGlobHint(t *testing.T) {
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(tempSidecarDir(t), "scopes.json"))
	repo := setupNestedRepo(t, "alpha", "shared", "package sub\n\nfunc Helper() {}\n")
	srv, _ := nestedRepoServer(t, []config.RepoEntry{{Path: repo, Name: "alpha", Project: "backend"}})
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{Name: "tests", Repos: []string{"alpha"}, Paths: []string{"*_test.go"}}))
	res := searchTextResponse(t, srv, map[string]any{"query": "Helper", "scope": "tests"})
	require.Empty(t, res["matches"])
	require.Contains(t, res["scope_note"], "**/")
}

func TestFacadeSearchTextPathGlobs(t *testing.T) {
	srv, dir := setupTestServer(t)
	for _, name := range []string{
		"internal/analysis/a.go", "internal/analysis/deep/nested_test.go",
		"internal/analysis/unit_test.go", "internal/analysis2/no_test.go",
	} {
		file := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte("package sample\n// globNeedle\n"), 0o644))
	}
	_, err := srv.indexer.Index(dir)
	require.NoError(t, err)
	srv.NoteSessionClient("search-globs", "omp-coding-agent", "1.0")
	ctx := WithSessionID(t.Context(), "search-globs")
	search := func(filter string, regex bool, limit int) *mcplib.CallToolResult {
		t.Helper()
		return callFacadeThroughMiddleware(t, srv, ctx, "search", map[string]any{
			"operation": "text", "query": "globNeedle",
			"options": map[string]any{"path": filter, "regexp": regex, "limit": limit},
			"output":  map[string]any{"format": "json"},
		})
	}
	const direct = "internal/analysis/unit_test.go"
	for _, regex := range []bool{false, true} {
		// Both a.go and deep/nested_test.go would exhaust an unscoped limit.
		res := search("internal/analysis/*_test.go", regex, 1)
		require.False(t, res.IsError, toolResultText(res))
		require.Equal(t, []string{direct}, searchTextMatchPaths(t, res))
	}
	res := search("*_test.go", false, 10)
	require.ElementsMatch(t, []string{direct, "internal/analysis/deep/nested_test.go", "internal/analysis2/no_test.go"}, searchTextMatchPaths(t, res))
	res = search("internal/analysis/*", false, 10)
	require.ElementsMatch(t, []string{direct, "internal/analysis/deep/nested_test.go", "internal/analysis/a.go"}, searchTextMatchPaths(t, res))
	res = search("./internal/analysis/**/*_test.go", false, 10)
	require.ElementsMatch(t, []string{direct, "internal/analysis/deep/nested_test.go"}, searchTextMatchPaths(t, res))
	res = search("internal/analysis/a.go,internal\\analysis\\?nit_test.go", false, 10)
	require.ElementsMatch(t, []string{direct, "internal/analysis/a.go"}, searchTextMatchPaths(t, res))
	miss := resultJSON(t, search("internal/*_test.go", false, 10))
	require.Empty(t, miss["matches"])
	require.Contains(t, miss["scope_note"], "**/")
	for _, bad := range []string{"internal/*[", strings.Repeat("x/", graphpath.MaxGlobSegments) + "*.go"} {
		res := search(bad, false, 10)
		require.True(t, res.IsError, toolResultText(res))
		require.Contains(t, toolResultText(res), "path glob")
	}
}

func TestFacadeSearchTextLiteralAlternation(t *testing.T) {
	srv, dir := setupTestServer(t)
	const body = "package main\nfunc HandleAlpha() {}\nfunc HandleBeta() {}\n// left|right\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "handlers.go"), []byte(body), 0o644))
	_, err := srv.indexer.Index(dir)
	require.NoError(t, err)
	srv.NoteSessionClient("search-modes", "omp-coding-agent", "1.0")
	ctx := WithSessionID(t.Context(), "search-modes")
	search := func(query string, options, output map[string]any) string {
		t.Helper()
		args := map[string]any{"operation": "text", "query": query}
		if options != nil {
			args["options"] = options
		}
		if output != nil {
			args["output"] = output
		}
		res := callFacadeThroughMiddleware(t, srv, ctx, "search", args)
		require.False(t, res.IsError, toolResultText(res))
		return toolResultText(res)
	}

	const query = "HandleAlpha|HandleBeta"
	const hint = "options.regexp:true"
	miss := search(query, nil, nil)
	require.Contains(t, miss, "matches: 0")
	require.Contains(t, miss, hint)
	require.NotContains(t, miss, "handlers.go:", "a hint must not retry the query as regex")
	regex := map[string]any{"regexp": true}
	hits := search(query, regex, nil)
	require.Contains(t, hits, "matches: 2")
	require.Contains(t, hits, "handlers.go:2")
	require.Contains(t, hits, "handlers.go:3")
	require.NotContains(t, hits, hint)
	literal := search("left|right", nil, nil)
	require.Contains(t, literal, "handlers.go:4")
	require.NotContains(t, literal, hint)

	for _, text := range []string{
		search(query, map[string]any{"regexp": false}, nil),
		search("MissingOne|MissingTwo", regex, nil),
		search("MissingOne", nil, nil),
		search("a || b", nil, nil),
		search(`a\|b`, nil, nil),
		search("[a|b]", nil, nil),
		search(query, nil, map[string]any{"max_bytes": 80}),
		search(query, nil, map[string]any{"format": "text"}),
	} {
		require.Contains(t, text, "matches: 0")
		require.NotContains(t, text, hint)
	}
	for _, format := range []string{"json", "gcx", "toon"} {
		text := search(query, nil, map[string]any{"format": format})
		require.NotContains(t, text, hint)
		if format == "json" {
			var result map[string]any
			require.NoError(t, json.Unmarshal([]byte(text), &result))
			require.EqualValues(t, 0, result["count"])
			require.Empty(t, result["matches"])
		}
	}
}

// A repo-scoped search_text greps only the scoped repository and attributes
// each hit through point reads of its own file, so repositories sharing the
// marker, the file path and the enclosing symbol's name change neither the
// matches nor what was read to attribute and enrich them.
func TestSearchTextScopedNeverScansAndRowsStayFlat(t *testing.T) {
	const body = "package svc\n\nfunc Handle() {\n\t// shared_scope_marker one\n\t// shared_scope_marker two\n}\n"
	serve := func(t *testing.T, repos int) (*Server, *scopedReadCounter) {
		gc := &config.GlobalConfig{}
		for i := range repos {
			name := "alpha"
			if i > 0 {
				name = fmt.Sprintf("unrelated%d", i)
			}
			gc.Repos = append(gc.Repos, config.RepoEntry{Path: setupSearchTextWorkspaceRepo(t, name, "shared", body), Name: name, Project: "backend"})
		}
		gc.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(gc.ConfigPath())
		require.NoError(t, err)
		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		counter := newScopedReadCounter(openContractCoreCapStore(t))
		mi := indexer.NewMultiIndexer(counter, reg, search.NewNull(), cm, zap.NewNop())
		registerMCPFixtureRepos(t, mi, cm)
		srv := NewServer(query.NewEngine(counter), counter, nil, nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm, MultiIndexer: mi})
		installContractCoreKindTestRuntime(t, srv)
		return srv, counter
	}
	for _, regexp := range []bool{false, true} {
		t.Run(fmt.Sprintf("regexp=%v", regexp), func(t *testing.T) {
			args := map[string]any{"query": "shared_scope_marker", "repo": "alpha"}
			if regexp {
				args["query"], args["regexp"] = "shared_scope_marker (one|two)", true
			}
			var baseline string
			var baselineRows map[string]int
			for _, repos := range []int{1, 6} {
				srv, counter := serve(t, repos)
				counter.reset()
				payload := scopedRowCall(t, srv, srv.handleSearchText, t.Context(), "search_text", args)
				require.Empty(t, counter.scans(), "a scoped search read the whole store")
				if repos == 1 {
					var out struct {
						Matches []enrichedTextMatch `json:"matches"`
					}
					require.NoError(t, json.Unmarshal([]byte(payload), &out))
					require.Len(t, out.Matches, 2)
					for _, match := range out.Matches {
						require.Equal(t, "alpha/main.go", match.Path)
						require.Equal(t, "Handle", match.SymbolName, "every hit is attributed to its enclosing function")
					}
					baseline, baselineRows = payload, counter.rows()
					require.NotEmpty(t, baselineRows)
					continue
				}
				require.JSONEq(t, baseline, payload, "unrelated repositories changed the scoped matches")
				require.Equal(t, baselineRows, counter.rows(), "unrelated repositories changed the rows a scoped search read")
			}
		})
	}
}
