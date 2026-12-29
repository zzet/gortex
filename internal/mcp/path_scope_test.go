//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func TestApplyPathFilter_AnchoredPrefix(t *testing.T) {
	mk := func(path string) *graph.Node {
		return &graph.Node{ID: path + "::S", Kind: graph.KindFunction, Name: "S", FilePath: path}
	}
	nodes := []*graph.Node{
		mk("services/billing/invoice.go"),   // under services/billing
		mk("services/billing/v2/refund.go"), // under services/billing (deeper)
		mk("services/billingX/other.go"),    // NOT under -- the prefix must align on a boundary
		mk("other/services/billing/x.go"),   // NOT under -- prefix is anchored at the start
		mk("libs/auth/token.go"),            // under libs/auth
	}

	got := compileSearchPaths([]string{"services/billing"}, nil).filter(nodes)
	gotPaths := map[string]bool{}
	for _, n := range got {
		gotPaths[n.FilePath] = true
	}
	require.True(t, gotPaths["services/billing/invoice.go"])
	require.True(t, gotPaths["services/billing/v2/refund.go"])
	require.False(t, gotPaths["services/billingX/other.go"], "billingX must not match the billing prefix")
	require.False(t, gotPaths["other/services/billing/x.go"], "the prefix is anchored at the path start")
	require.False(t, gotPaths["libs/auth/token.go"])

	// Multi-path: union of two prefixes.
	multi := compileSearchPaths([]string{"services/billing", "libs/auth"}, nil).filter(nodes)
	require.Len(t, multi, 3)

	// Slash normalisation: leading "./", trailing slash, back-slashes.
	norm := compileSearchPaths([]string{"./services/billing/"}, nil).filter(nodes)
	require.Len(t, norm, 2)

	// Empty filter is a no-op.
	require.Len(t, compileSearchPaths(nil, nil).filter(nodes), len(nodes))
}

func TestApplyPathFilter_StripsRepoPrefix(t *testing.T) {
	// In multi-repo mode FilePath is repo-prefixed; the filter is
	// expressed relative to the repo root and must still match.
	n := &graph.Node{
		ID: "x", Kind: graph.KindFunction, Name: "S",
		FilePath:   "billing-repo/services/billing/invoice.go",
		RepoPrefix: "billing-repo",
	}
	got := compileSearchPaths([]string{"services/billing"}, nil).filter([]*graph.Node{n})
	require.Len(t, got, 1, "repo prefix should be stripped before the anchored match")
}

func TestSavedScope_PathsJSONRoundTrip(t *testing.T) {
	path := filepath.Join(tempSidecarDir(t), "scopes.json")
	st := newScopeStore(path, nil)
	require.NoError(t, st.put(SavedScope{
		Name:  "billing",
		Repos: []string{"monorepo"},
		Paths: []string{"services/billing", "libs/money"},
	}))
	got, ok := newScopeStore(path, nil).get("billing")
	require.True(t, ok)
	require.Equal(t, []string{"services/billing", "libs/money"}, got.Paths)

	// A scope with no Paths round-trips with the field omitted (the
	// back-compat shape) -- decoding an old scopes.json still works.
	require.NoError(t, st.put(SavedScope{Name: "repo-only", Repos: []string{"r"}}))
	plain, ok := newScopeStore(path, nil).get("repo-only")
	require.True(t, ok)
	require.Nil(t, plain.Paths)
}

func TestResolvePathFilter_Sources(t *testing.T) {
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(tempSidecarDir(t), "scopes.json"))
	g := graph.New()
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{
		Name: "billing", Repos: []string{"r"}, Paths: []string{"services/billing"},
	}))

	// From the explicit path argument.
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": "libs/auth, libs/money"}
	got := srv.resolvePathFilter(context.Background(), req, fieldQuery{}).paths
	require.ElementsMatch(t, []string{"libs/auth", "libs/money"}, got)

	// From an inline path: clause.
	got = srv.resolvePathFilter(context.Background(), mcplib.CallToolRequest{}, fieldQuery{Path: "internal/auth"}).paths
	require.Equal(t, []string{"internal/auth"}, got)

	// From a path-bearing saved scope.
	req2 := mcplib.CallToolRequest{}
	req2.Params.Arguments = map[string]any{"scope": "billing"}
	got = srv.resolvePathFilter(context.Background(), req2, fieldQuery{}).paths
	require.Equal(t, []string{"services/billing"}, got)

	// All three union together.
	req3 := mcplib.CallToolRequest{}
	req3.Params.Arguments = map[string]any{"path": "a/b", "scope": "billing"}
	got = srv.resolvePathFilter(context.Background(), req3, fieldQuery{Path: "c/d"}).paths
	require.ElementsMatch(t, []string{"a/b", "c/d", "services/billing"}, got)
}

func TestResolvePathFilter_BraceSources(t *testing.T) {
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(tempSidecarDir(t), "scopes.json"))
	g := graph.New()
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{
		Name: "grouped", Repos: []string{"r"}, Paths: []string{"services/{billing,auth}"},
	}))

	// Mixed CSV: a brace entry expands beside a plain entry.
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": "libs/{money,other},services/billing/*.go"}
	got := srv.resolvePathFilter(context.Background(), req, fieldQuery{}).paths
	require.ElementsMatch(t, []string{"libs/money", "libs/other", "services/billing/*.go"}, got)

	// Inline path:: a brace group expands and no longer rides as a
	// literal substring clause.
	pf := srv.resolvePathFilter(context.Background(), mcplib.CallToolRequest{}, fieldQuery{Path: "services/{billing,auth}"})
	require.NoError(t, pf.err)
	require.ElementsMatch(t, []string{"services/billing", "services/auth"}, pf.paths)
	require.Empty(t, pf.fq.Path)

	// Inline path: is one literal: the group expands, the plain comma
	// after it stays literal rather than becoming a second entry.
	pf = srv.resolvePathFilter(context.Background(), mcplib.CallToolRequest{}, fieldQuery{Path: "a/{b,c},d/e"})
	require.NoError(t, pf.err)
	require.ElementsMatch(t, []string{"a/b,d/e", "a/c,d/e"}, pf.paths)

	// Saved scope paths expand at use time.
	req2 := mcplib.CallToolRequest{}
	req2.Params.Arguments = map[string]any{"scope": "grouped"}
	got = srv.resolvePathFilter(context.Background(), req2, fieldQuery{}).paths
	require.ElementsMatch(t, []string{"services/billing", "services/auth"}, got)

	// A brace group with no comma is ordinary literal text.
	litReq := mcplib.CallToolRequest{}
	litReq.Params.Arguments = map[string]any{"path": "src/{id}"}
	require.Equal(t, []string{"src/{id}"}, srv.resolvePathFilter(context.Background(), litReq, fieldQuery{}).paths)

	// A stored scope holding a template path stays usable as-is.
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{
		Name: "tmpl", Repos: []string{"r"}, Paths: []string{"tmpl/{{cookiecutter.project_slug}}"},
	}))
	tmplReq := mcplib.CallToolRequest{}
	tmplReq.Params.Arguments = map[string]any{"scope": "tmpl"}
	pf = srv.resolvePathFilter(context.Background(), tmplReq, fieldQuery{})
	require.NoError(t, pf.err)
	require.Equal(t, []string{"tmpl/{{cookiecutter.project_slug}}"}, pf.paths)

	// Malformed and explosive groups refuse the whole filter from every
	// source, rather than narrowing silently.
	for _, bad := range []string{
		"src/{api,{web}}", "src/{api,,web}", "src/{api,web",
		strings.Repeat("{a,b}", 7),
	} {
		badReq := mcplib.CallToolRequest{}
		badReq.Params.Arguments = map[string]any{"path": bad}
		require.Error(t, srv.resolvePathFilter(context.Background(), badReq, fieldQuery{}).err, bad)
		require.Error(t, srv.resolvePathFilter(context.Background(), mcplib.CallToolRequest{}, fieldQuery{Path: bad}).err, bad)
	}
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{
		Name: "broken", Repos: []string{"r"}, Paths: []string{"src/{api,{web}}"},
	}))
	scopeReq := mcplib.CallToolRequest{}
	scopeReq.Params.Arguments = map[string]any{"scope": "broken"}
	pf = srv.resolvePathFilter(context.Background(), scopeReq, fieldQuery{})
	require.Error(t, pf.err)
	require.Contains(t, pf.err.Error(), `scope "broken"`)
	require.NotContains(t, pf.err.Error(), "fewer paths")

	// A legacy saved scope already over the total cap gets the
	// scope-aware wording; a malformed one (above) does not.
	manyPaths := make([]string, 257)
	for i := range manyPaths {
		manyPaths[i] = fmt.Sprintf("legacy/%d", i)
	}
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{
		Name: "billing", Repos: []string{"r"}, Paths: manyPaths,
	}))
	legacyReq := mcplib.CallToolRequest{}
	legacyReq.Params.Arguments = map[string]any{"scope": "billing"}
	pf = srv.resolvePathFilter(context.Background(), legacyReq, fieldQuery{})
	require.Error(t, pf.err)
	require.ErrorIs(t, pf.err, graphpath.ErrTooManyPaths)
	require.Contains(t, pf.err.Error(), `scope "billing"`)
	require.Contains(t, pf.err.Error(), "fewer paths")

	// The 256 cap binds the union of sources: 192 explicit + 64 inline
	// expansions pass; one more explicit entry refuses.
	exactReq := mcplib.CallToolRequest{}
	exactReq.Params.Arguments = map[string]any{"path": strings.Repeat("x,", 191) + "x"}
	pf = srv.resolvePathFilter(context.Background(), exactReq, fieldQuery{Path: strings.Repeat("{a,b}", 6)})
	require.NoError(t, pf.err)
	require.Len(t, pf.paths, 256)
	overReq := mcplib.CallToolRequest{}
	overReq.Params.Arguments = map[string]any{"path": strings.Repeat("x,", 192) + "x"}
	pf = srv.resolvePathFilter(context.Background(), overReq, fieldQuery{Path: strings.Repeat("{a,b}", 6)})
	require.Error(t, pf.err)
	require.Contains(t, pf.err.Error(), "256")

	// A stored scope alone can push an exactly-256 input over the cap:
	// the same 192 + 64 plus the grouped scope's two paths refuses.
	scopedReq := mcplib.CallToolRequest{}
	scopedReq.Params.Arguments = map[string]any{"path": strings.Repeat("x,", 191) + "x", "scope": "grouped"}
	pf = srv.resolvePathFilter(context.Background(), scopedReq, fieldQuery{Path: strings.Repeat("{a,b}", 6)})
	require.Error(t, pf.err)
	require.Contains(t, pf.err.Error(), "256")
	// The scope alone is within the cap; only the combination exceeds,
	// so the error must not send the caller to re-save the scope.
	require.Contains(t, pf.err.Error(), "combined")
	require.NotContains(t, pf.err.Error(), "fewer paths")
	require.ErrorIs(t, pf.err, graphpath.ErrTooManyPaths)
}

// pathScopeServer builds a single-repo server with symbols spread
// across distinct sub-paths so a path filter is observable.
func pathScopeServer(t *testing.T) *Server {
	t.Helper()
	g := graph.New()
	// Every symbol is retrievable by its whole name and by each of the
	// camelCase words in it, so the queries below reach all three and
	// only the path filter can confine the result.
	ob := newOrderedBackend()
	files := map[string]string{
		"services/billing/Invoice.go": "BillingInvoice",
		"services/auth/Login.go":      "AuthLogin",
		"libs/money/Amount.go":        "MoneyAmount",
	}
	tokens := map[string][]string{
		"BillingInvoice": {"billinginvoice", "billing", "invoice"},
		"AuthLogin":      {"authlogin", "auth", "login"},
		"MoneyAmount":    {"moneyamount", "money", "amount"},
	}
	for path, name := range files {
		id := path + "::" + name
		g.AddNode(&graph.Node{
			ID: id, Kind: graph.KindFunction, Name: name,
			FilePath: path, StartLine: 1, EndLine: 5, Language: "go",
		})
		for _, tok := range tokens[name] {
			ob.put(tok, id)
		}
	}
	eng := query.NewEngine(g)
	eng.SetSearch(ob)
	return NewServer(eng, g, nil, nil, zap.NewNop(), nil)
}

// TestSearchSymbols_PathScoping confirms the path argument confines
// search_symbols results to the named sub-path.
func TestSearchSymbols_PathScoping(t *testing.T) {
	srv := pathScopeServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	// Query a token every symbol's path shares -- only the path
	// filter should confine the result.
	req.Params.Arguments = map[string]any{"query": "BillingInvoice OR AuthLogin OR MoneyAmount", "path": "services/billing"}
	res, err := srv.handleSearchSymbols(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	for _, r := range resp["results"].([]any) {
		fp := r.(map[string]any)["file_path"].(string)
		require.Contains(t, fp, "services/billing", "path scoping leaked a result outside services/billing: %s", fp)
	}
	require.NotEmpty(t, resp["results"], "the in-scope billing symbol should still be found")
}

// TestSearchSymbols_BracePathScoping confirms flat brace alternatives in
// the path argument and in an inline path: clause confine actual
// search_symbols results, before the limit is applied.
func TestSearchSymbols_BracePathScoping(t *testing.T) {
	srv := pathScopeServer(t)
	search := func(args map[string]any) []string {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "search_symbols"
		req.Params.Arguments = args
		res, err := srv.handleSearchSymbols(context.Background(), req)
		require.NoError(t, err)
		require.False(t, res.IsError)
		var resp map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
		var paths []string
		for _, r := range resp["results"].([]any) {
			paths = append(paths, r.(map[string]any)["file_path"].(string))
		}
		return paths
	}
	const q = "BillingInvoice OR AuthLogin OR MoneyAmount"

	// Two expanded directories match; libs/money does not.
	got := search(map[string]any{"query": q, "path": "services/{billing,auth}"})
	require.ElementsMatch(t, []string{"services/billing/Invoice.go", "services/auth/Login.go"}, got)

	// Inline path: carries the same expansion.
	got = search(map[string]any{"query": q + " path:services/{billing,auth}"})
	require.ElementsMatch(t, []string{"services/billing/Invoice.go", "services/auth/Login.go"}, got)

	// A group whose other alternative matches nothing still confines.
	got = search(map[string]any{"query": q, "path": "services/{billing,shipping}"})
	require.Equal(t, []string{"services/billing/Invoice.go"}, got)

	// Expansion happens before the limit: a page of one is filled from
	// the expanded set, never squeezed out by unscoped rows.
	got = search(map[string]any{"query": q, "path": "services/{billing,auth}", "limit": 1})
	require.Len(t, got, 1)
	require.Contains(t, []string{"services/billing/Invoice.go", "services/auth/Login.go"}, got[0])

	// A nested group is a tool error, not an empty page.
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": q, "path": "services/{billing,{auth}}"}
	res, err := srv.handleSearchSymbols(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsError)
}

// TestFindFiles_BraceGlobAndPath confirms flat brace alternatives expand
// in both the glob and the path argument of find_files, with glob
// basename behaviour preserved and literal paths still anchored.
func TestFindFiles_BraceGlobAndPath(t *testing.T) {
	g := graph.New()
	for _, p := range []string{
		"src/api/a.go", "src/web/b.js", "src/web/c.go", "src/other/d.go", "top.go",
	} {
		g.AddNode(&graph.Node{ID: p, Kind: graph.KindFile, FilePath: p, Language: "go"})
	}
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)

	find := func(args map[string]any) []string {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "find_files"
		req.Params.Arguments = args
		res, err := srv.handleFindFiles(context.Background(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "args %v", args)
		var resp struct {
			Files []struct {
				Path string `json:"path"`
			} `json:"files"`
			Count     int  `json:"count"`
			Truncated bool `json:"truncated"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
		paths := make([]string, 0, len(resp.Files))
		for _, f := range resp.Files {
			paths = append(paths, f.Path)
		}
		return paths
	}

	// Multiple groups in the glob: directories x extensions.
	got := find(map[string]any{"glob": "src/{api,web}/*.{go,js}"})
	require.ElementsMatch(t, []string{"src/api/a.go", "src/web/b.js", "src/web/c.go"}, got)

	// The brace path argument stays anchored: other/ and top.go are out.
	got = find(map[string]any{"glob": "*.go", "path": "src/{api,web}"})
	require.ElementsMatch(t, []string{"src/api/a.go", "src/web/c.go"}, got)

	// A bare basename glob still matches at any depth (other/ included).
	got = find(map[string]any{"glob": "*.{go,js}"})
	require.ElementsMatch(t, []string{"src/api/a.go", "src/web/b.js", "src/web/c.go", "src/other/d.go", "top.go"}, got)

	// Malformed groups in either argument refuse before any scan.
	for _, args := range []map[string]any{
		{"glob": "src/{api,{web}}/*.go"},
		{"glob": "*.go", "path": "src/{api,{web}}"},
	} {
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = args
		res, err := srv.handleFindFiles(context.Background(), req)
		require.NoError(t, err)
		require.True(t, res.IsError, "args %v", args)
	}
}

// TestSmartContext_PathScoping confirms smart_context honours the
// path argument.
func TestSmartContext_PathScoping(t *testing.T) {
	srv := pathScopeServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "smart_context"
	req.Params.Arguments = map[string]any{"task": "work on billing invoice login amount", "path": "services/billing"}
	res, err := srv.handleSmartContext(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	if syms, ok := resp["relevant_symbols"].([]any); ok {
		for _, s := range syms {
			if fp, ok := s.(map[string]any)["file_path"].(string); ok && fp != "" {
				require.Contains(t, fp, "services/billing",
					"smart_context path scoping leaked %s", fp)
			}
		}
	}
}
