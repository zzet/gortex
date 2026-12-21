//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// #2289: the typo matcher must not turn one scope selector into another. A
// lone ref on a tool that declares only repo stays ref, so the guard can
// report or refuse it instead of the call silently filtering by repo.
func TestReconcileNeverAliasesOneScopeSelectorToAnother(t *testing.T) {
	declared := toolParams{"repo": "string", "query": "string"}

	args := map[string]any{"ref": "v1.2"}
	require.Empty(t, reconcileArgKeys(args, declared))
	require.Equal(t, map[string]any{"ref": "v1.2"}, args)

	// A genuine misspelling of a selector is still corrected.
	args = map[string]any{"repoo": "gortex"}
	require.Equal(t, []paramRewrite{{from: "repoo", to: "repo"}}, reconcileArgKeys(args, declared))
	require.Equal(t, map[string]any{"repo": "gortex"}, args)
}

// #2289: the dispatch middleware honours file (or a file selector inside a
// container) only on tools that declare the key. Facade envelopes are open,
// so facade calls keep every key.
func TestRequestTargetsFileHonoursOnlyDeclaredKeys(t *testing.T) {
	srv, _ := setupTestServer(t)
	request := func(tool string, args map[string]any) *mcplib.CallToolRequest {
		req := mcplib.CallToolRequest{}
		req.Params.Name = tool
		req.Params.Arguments = args
		return &req
	}

	require.False(t, srv.requestTargetsFile(request("search_symbols", map[string]any{"query": "x", "file": "main.go"})),
		"search_symbols does not declare file")
	require.False(t, srv.requestTargetsFile(request("find_usages", map[string]any{"id": "x", "target": map[string]any{"file": "main.go"}})),
		"find_usages does not declare target")
	require.True(t, srv.requestTargetsFile(request("api_impact", map[string]any{"file": "main.go"})),
		"api_impact declares file")
	require.True(t, srv.requestTargetsFile(request("trace", map[string]any{"target": map[string]any{"file": "main.go"}})),
		"a facade selector still targets a file")
}

// The middleware runs on every call, and most requests carry no file: that
// path must not look up the tool's schema, so it allocates nothing.
func TestRequestTargetsFileWithoutFileAllocatesNothing(t *testing.T) {
	srv, _ := setupTestServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	req.Params.Arguments = map[string]any{"query": "helper", "limit": 5}
	allocs := testing.AllocsPerRun(100, func() {
		if srv.requestTargetsFile(&req) {
			t.Fatal("a request without file targets no file")
		}
	})
	require.Zero(t, allocs)
}

// #2289: allow_secrets serves withheld values verbatim, so batch_symbols turns
// it on only for a JSON boolean, never for the string "true". An explicit null
// counts as absent (clients send null for unset optional parameters), so it is
// accepted and the value stays withheld.
func TestBatchSymbolsAllowSecretsMustBeBoolean(t *testing.T) {
	dir := t.TempDir()
	const secret = "YamlSecretValue123"
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config", "app.yaml"), []byte("db:\n  password: "+secret+"\n  host: localhost\n"), 0o644))
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()

	var ids []string
	for _, n := range g.AllNodes() {
		if strings.HasSuffix(filepath.ToSlash(n.FilePath), "config/app.yaml") {
			ids = append(ids, n.ID)
		}
	}
	require.NotEmpty(t, ids, "the yaml config is indexed")
	call := func(value any) *mcplib.CallToolResult {
		return callTool(t, srv, "batch_symbols", map[string]any{
			"ids": strings.Join(ids, ","), "include_source": true, "allow_secrets": value,
		})
	}

	for _, value := range []any{"true", 1, "yes"} {
		res := call(value)
		require.True(t, res.IsError, "allow_secrets %#v must be refused", value)
		require.Contains(t, guardResultText(res), "allow_secrets must be a boolean")
	}
	for _, value := range []any{nil, false} {
		res := call(value)
		require.False(t, res.IsError, "allow_secrets %v is accepted: %s", value, guardResultText(res))
		require.NotContains(t, guardResultText(res), secret, "allow_secrets %v keeps the value withheld", value)
	}
	res := call(true)
	require.False(t, res.IsError, guardResultText(res))
	require.Contains(t, guardResultText(res), secret, "allow_secrets true serves the value")
}

// #2289: trace.graph lowers to graph_query without running graph_query's
// argument guard, so the keys it forwards must be ones graph_query declares.
// Then a scope or compact option means the same through the facade as on a
// direct call, where reject mode accepts it.
func TestTraceGraphAndGraphQueryAcceptTheSameKeys(t *testing.T) {
	srv, _ := setupTestServer(t)
	require.NotNil(t, srv.facades)
	st := srv.mcpServer.GetTool("graph_query")
	require.NotNil(t, st, "graph_query is registered")
	declared, closed := toolArgGuardKeys(st.Tool)
	require.True(t, closed, "graph_query has a closed schema")

	options := map[string]any{
		"query":   "MATCH (n) RETURN n LIMIT 1",
		"repo":    "gortex",
		"project": "core",
		"ref":     "main",
		"scope":   "saved",
		"compact": true,
	}

	// Through the facade: capture exactly what trace.graph hands graph_query.
	srv.facades.capture(st.Tool, func(_ context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		return mcplib.NewToolResultJSON(req.GetArguments())
	})
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"operation": "graph", "options": options}
	res, err := srv.handleFacade(context.Background(), "trace", req)
	require.NoError(t, err)
	require.False(t, res.IsError, guardResultText(res))
	lowered := unmarshalResult(t, res)
	for key := range options {
		require.Contains(t, lowered, key, "trace.graph forwards %s to graph_query", key)
	}
	for key := range lowered {
		if argReadExemptKey(key) {
			continue
		}
		_, ok := declared[key]
		require.True(t, ok, "trace.graph forwards %s, which graph_query does not declare", key)
	}

	// Directly: reject mode accepts the same keys.
	t.Setenv(toolArgGuardEnv, "reject")
	for key, value := range options {
		if key == "query" {
			continue
		}
		direct := callTool(t, srv, "graph_query", map[string]any{"query": options["query"], key: value})
		require.False(t, strings.Contains(guardResultText(direct), "does not accept option"),
			"graph_query refused %s under reject: %s", key, guardResultText(direct))
	}
}
