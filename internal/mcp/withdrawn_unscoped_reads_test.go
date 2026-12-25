//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// TestMCPUnscopedReadsExcludeWithdrawnRepoWhileHeld verifies end-to-end through
// the real MCP tool handlers (search_symbols, get_symbol, find_usages, and
// search_text literal + regex) that withdrawing a repository while holding its
// physical removal hides every row of the departing repository while keeping
// prefix-collision siblings ("app-v2") and live cross-repo callers intact.
func TestMCPUnscopedReadsExcludeWithdrawnRepoWhileHeld(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	ctx := context.Background()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	store, err := store_sqlite.Open(filepath.Join(dir, "mcp-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	reg := testRegistry()
	searchBackend := search.NewSwappable(search.NewSymbolSearcherBackend(store))
	mi := indexer.NewMultiIndexer(store, reg, searchBackend, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	eng := query.NewEngine(store)
	eng.SetSearch(searchBackend)
	singleton := indexer.New(store, reg, config.IndexConfig{}, zap.NewNop())
	t.Cleanup(singleton.Close)
	srv := NewServer(eng, store, singleton, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	t.Cleanup(func() {
		srv.DrainBackground()
		if srv.lifecycle != nil {
			_ = srv.lifecycle.Close()
		}
	})
	srv.PublishReadiness("ready", true, nil)

	writeRepo := func(name, content string) string {
		root := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(root, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/"+name+"\n\ngo 1.22\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte(content), 0o644))
		gitInitWorktreeRepo(t, root)
		return root
	}

	appRoot := writeRepo("app", `package main

// SharedWithdrawnToken appears in both repos.
func SharedHandler() int { return 1 }
func DepartingOnly() int { return SharedHandler() }
`)
	appV2Root := writeRepo("app-v2", `package main

// SharedWithdrawnToken appears in both repos.
func SharedHandler() int { return 2 }
func LiveCaller() int { return SharedHandler() }
`)
	coreRoot := writeRepo("core", `package main

func CoreTarget() int { return 42 }
`)

	for _, entry := range []struct {
		root string
		name string
	}{
		{appRoot, "app"},
		{appV2Root, "app-v2"},
		{coreRoot, "core"},
	} {
		prefix, status := trackRepoPrefix(t, srv, map[string]any{"path": entry.root, "name": entry.name})
		require.Equal(t, "tracked", status)
		require.Equal(t, entry.name, prefix)
	}

	// Add explicit cross-repo usage edges into core/main.go::CoreTarget from both
	// app (departing) and app-v2 (live prefix-collision sibling).
	require.NoError(t, store.AddBatchChecked(nil, []*graph.Edge{
		{From: "app/main.go::SharedHandler", To: "core/main.go::CoreTarget", Kind: graph.EdgeCalls, FilePath: "app/main.go", Line: 4, CrossRepo: true},
		{From: "app-v2/main.go::SharedHandler", To: "core/main.go::CoreTarget", Kind: graph.EdgeCalls, FilePath: "app-v2/main.go", Line: 4, CrossRepo: true},
	}))

	// Hold physical removal via a base-corpus pin, then untrack "app" via MCP.
	pin := srv.lifecycle.ViewLeases().AcquireBaseCorpus("app")
	require.True(t, pin.OwnerPinned())
	pinReleased := false
	releasePin := func() {
		if !pinReleased {
			pin.Release()
			pinReleased = true
		}
	}
	t.Cleanup(releasePin)

	untrackReq := mcplib.CallToolRequest{}
	untrackReq.Params.Name = "untrack_repository"
	untrackReq.Params.Arguments = map[string]any{"path": appRoot, "confirm": true}
	untrackRes, err := srv.handleUntrackRepository(ctx, untrackReq)
	require.NoError(t, err)
	require.False(t, untrackRes.IsError, "untrack_repository failed: %+v", untrackRes.Content)

	// Confirm physical rows of "app" are STILL in SQLite while removal is held.
	require.NotNil(t, store.Unfiltered().GetNode("app/main.go::SharedHandler"),
		"fixture precondition: held removal must keep physical rows in SQLite")

	call := func(name string, args map[string]any, fn func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)) string {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Name = name
		req.Params.Arguments = args
		res, err := srv.wrapToolHandler(fn)(ctx, req)
		require.NoError(t, err, "%s returned error", name)
		require.False(t, res.IsError, "%s returned tool error: %+v", name, res.Content)
		return extractTextFromContent(t, res.Content)
	}

	// 1. Unscoped search_symbols excludes "app" and fills limit=1 with live "app-v2".
	{
		raw := call("search_symbols", map[string]any{"query": "SharedHandler", "limit": 1, "format": "json"}, srv.handleSearchSymbols)
		assert.NotContains(t, raw, `"app/main.go`)
		assert.Contains(t, raw, `app-v2/main.go::SharedHandler`)
	}
	{
		raw := call("search_symbols", map[string]any{"query": "DepartingOnly", "limit": 10, "format": "json"}, srv.handleSearchSymbols)
		assert.NotContains(t, raw, `app/main.go::DepartingOnly`)
	}

	// 2. Unscoped get_symbol refuses/misses departing node while returning live sibling.
	{
		req := mcplib.CallToolRequest{}
		req.Params.Name = "get_symbol"
		req.Params.Arguments = map[string]any{"id": "app/main.go::SharedHandler", "format": "json"}
		res, err := srv.wrapToolHandler(srv.handleGetSymbol)(ctx, req)
		require.NoError(t, err)
		body := extractTextFromContent(t, res.Content)
		assert.Contains(t, body, `"condition":"symbol_not_found"`,
			"get_symbol must report symbol_not_found for withdrawn symbol: %s", body)
	}
	{
		raw := call("get_symbol", map[string]any{"id": "app-v2/main.go::SharedHandler", "format": "json"}, srv.handleGetSymbol)
		assert.Contains(t, raw, `app-v2/main.go::SharedHandler`)
	}

	// 3. Unscoped find_usages on core/main.go::CoreTarget excludes withdrawn caller "app"
	//    while preserving live caller "app-v2".
	{
		raw := call("find_usages", map[string]any{"id": "core/main.go::CoreTarget", "format": "json"}, srv.handleFindUsages)
		assert.NotContains(t, raw, `app/main.go::SharedHandler`)
		assert.Contains(t, raw, `app-v2/main.go::SharedHandler`)
	}

	// 4. Unscoped search_text (literal + regexp) excludes withdrawn repo while keeping app-v2.
	for _, useRegex := range []bool{false, true} {
		q := "SharedWithdrawnToken"
		if useRegex {
			q = "SharedWithdrawn[A-Za-z]+"
		}
		raw := call("search_text", map[string]any{"query": q, "regexp": useRegex, "limit": 1, "format": "json"}, srv.handleSearchText)
		var decoded struct {
			Matches []struct {
				Path string `json:"path"`
			} `json:"matches"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &decoded), "raw=%s", raw)
		require.NotEmpty(t, decoded.Matches, "limit=1 must fill with live app-v2 match (regexp=%v)", useRegex)
		for _, m := range decoded.Matches {
			assert.False(t, strings.HasPrefix(m.Path, "app/"), "search_text leaked withdrawn file %q", m.Path)
			assert.True(t, strings.HasPrefix(m.Path, "app-v2/"), "expected app-v2 match, got %q", m.Path)
		}
	}

	releasePin()
}
