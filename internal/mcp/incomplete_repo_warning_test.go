//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func TestFailedIndexRepositoryMarksIncompleteUntilRebuilt(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "graph.sqlite")
	store, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	alphaDir := filepath.Join(tmp, "alpha")
	betaDir := filepath.Join(tmp, "beta")
	require.NoError(t, os.MkdirAll(alphaDir, 0o755))
	require.NoError(t, os.MkdirAll(betaDir, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(betaDir, "go.mod"), []byte("module example.com/beta\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(betaDir, "main.go"), []byte("package beta\n\ntype BetaBase interface {\n\tDo()\n}\n\nfunc BetaTarget() {}\nfunc BetaCaller() { BetaTarget() }\n"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "go.mod"), []byte("module example.com/alpha\n\ngo 1.21\n\nrequire example.com/beta v0.0.0\n\nreplace example.com/beta => ../beta\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "core.go"), []byte("package alpha\n\nimport \"example.com/beta\"\n\ntype AlphaSub struct {\n\tbeta.BetaBase\n}\n\nfunc AlphaTarget() {}\nfunc AlphaCaller() { AlphaTarget(); beta.BetaTarget() }\n"), 0o644))

	cfgPath := filepath.Join(tmp, "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: alphaDir, Name: "alpha", Workspace: "shared"},
			{Path: betaDir, Name: "beta", Workspace: "shared"},
		},
	}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	searcher := search.NewNull()
	mi := indexer.NewMultiIndexer(store, reg, searcher, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(t.Context()) })

	_, err = mi.TrackRepo(config.RepoEntry{Path: betaDir, Name: "beta", Workspace: "shared"})
	require.NoError(t, err)
	_, err = mi.TrackRepo(config.RepoEntry{Path: alphaDir, Name: "alpha", Workspace: "shared"})
	require.NoError(t, err)

	engine := query.NewEngine(store)
	engine.SetSearch(searcher)
	srv := NewServer(engine, store, mi.GetIndexer("alpha"), nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:  mi,
		ConfigManager: cm,
	})

	callTool := func(name string, args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		tool := srv.mcpServer.GetTool(name)
		require.NotNil(t, tool, "missing tool %s", name)
		req := mcplib.CallToolRequest{}
		req.Params.Name = name
		req.Params.Arguments = args
		res, callErr := tool.Handler(ctx, req)
		require.NoError(t, callErr)
		return res
	}

	alphaSymID := "alpha/core.go::AlphaTarget"
	betaSymID := "beta/main.go::BetaTarget"
	betaBaseID := "beta/main.go::BetaBase"
	store.AddEdge(&graph.Edge{
		From:       "alpha/core.go::AlphaSub",
		To:         betaBaseID,
		Kind:       graph.EdgeExtends,
		FilePath:   "alpha/core.go",
		Line:       5,
		Confidence: 1.0,
		Origin:     graph.OriginASTResolved,
	})

	// Confirm the cross-repository call and type hierarchy from alpha to beta are present before failure.
	callersBeforeRes := callTool("get_callers", map[string]any{"id": betaSymID, "repo": "*", "format": "json"})
	var callersBeforeBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(callersBeforeRes)), &callersBeforeBody))
	assert.NotContains(t, callersBeforeBody, "index_warning")
	assert.Contains(t, toolResultText(callersBeforeRes), "alpha/core.go::AlphaCaller", "cross-repo caller from alpha should be present before failure")

	hierBeforeRes := callTool("get_class_hierarchy", map[string]any{"id": betaBaseID, "direction": "down", "repo": "*", "format": "json"})
	var hierBeforeBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(hierBeforeRes)), &hierBeforeBody))
	assert.NotContains(t, hierBeforeBody, "index_warning")
	assert.Contains(t, toolResultText(hierBeforeRes), "alpha/core.go::AlphaSub", "cross-repo subclass/impl from alpha should be present before failure")

	// Force a write error on nodes for alpha after eviction.
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
		CREATE TRIGGER block_alpha_nodes
		BEFORE INSERT ON nodes
		WHEN NEW.repo_prefix = 'alpha'
		BEGIN
			SELECT RAISE(ABORT, 'simulated disk full');
		END;
	`)
	require.NoError(t, err)

	// Calling index_repository for alpha fails after evicting old rows.
	idxRes := callTool("index_repository", map[string]any{"path": "alpha"})
	require.True(t, idxRes.IsError, "index_repository should report the forced write error")

	// 1. search_symbols for alpha carries the incomplete-index warning.
	searchAlphaRes := callTool("search_symbols", map[string]any{"query": "AlphaTarget", "repo": "alpha", "format": "json"})
	var searchAlphaBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(searchAlphaRes)), &searchAlphaBody))
	assert.Equal(t, false, searchAlphaBody["index_complete"])
	warn, ok := searchAlphaBody["index_warning"].(map[string]any)
	require.True(t, ok, "search_symbols for alpha should carry index_warning: %v", searchAlphaBody)
	assert.Equal(t, "index_incomplete", warn["code"])
	assert.Contains(t, warn["message"], "index_repository")
	assert.Contains(t, warn["message"], "index rebuild failed")
	assert.NotContains(t, warn["message"], "simulated disk full")
	assert.Contains(t, mi.ReplacementFailure("alpha"), "simulated disk full")

	// 2. get_callers for alpha replaces the mistyped-id caveat with coverage_incomplete.
	callersAlphaRes := callTool("get_callers", map[string]any{"id": alphaSymID, "format": "json"})
	var callersAlphaBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(callersAlphaRes)), &callersAlphaBody))
	assert.Equal(t, false, callersAlphaBody["index_complete"])
	caveat, ok := callersAlphaBody["caveat"].(map[string]any)
	require.True(t, ok, "get_callers for alpha should carry a caveat: %v", callersAlphaBody)
	assert.Equal(t, string(graph.ZeroEdgeCoverageIncomplete), caveat["class"])
	assert.NotContains(t, caveat["message"], "mistyped")
	assert.Contains(t, caveat["message"], "index_repository")

	// 3. Answers scoped narrowly to another repository (beta) do NOT carry the incomplete-index notice,
	// whereas workspace-wide cross-repository traversals (repo: "*") on beta's healthy target DO warn
	// because callers from incomplete alpha can be missing.
	searchBetaRes := callTool("search_symbols", map[string]any{"query": "BetaTarget", "repo": "beta", "format": "json"})
	var searchBetaBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(searchBetaRes)), &searchBetaBody))
	assert.NotContains(t, searchBetaBody, "index_warning")

	callersBetaNarrowRes := callTool("get_callers", map[string]any{"id": betaSymID, "repo": "beta", "format": "json"})
	var callersBetaNarrowBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(callersBetaNarrowRes)), &callersBetaNarrowBody))
	assert.NotContains(t, callersBetaNarrowBody, "index_warning", "explicit repo: beta narrow control must not warn for incomplete alpha")

	callersBetaWideRes := callTool("get_callers", map[string]any{"id": betaSymID, "repo": "*", "format": "json"})
	var callersBetaWideBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(callersBetaWideRes)), &callersBetaWideBody))
	assert.Equal(t, false, callersBetaWideBody["index_complete"])
	wideWarn, ok := callersBetaWideBody["index_warning"].(map[string]any)
	require.True(t, ok, "get_callers with repo: \"*\" must warn when in-scope alpha is incomplete: %v", callersBetaWideBody)
	assert.Equal(t, "index_incomplete", wideWarn["code"])
	assert.Contains(t, wideWarn["message"], "alpha")

	hierBetaNarrowRes := callTool("get_class_hierarchy", map[string]any{"id": betaBaseID, "direction": "down", "repo": "beta", "format": "json"})
	var hierBetaNarrowBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(hierBetaNarrowRes)), &hierBetaNarrowBody))
	assert.NotContains(t, hierBetaNarrowBody, "index_warning", "explicit repo: beta narrow control for get_class_hierarchy must not warn for incomplete alpha")

	hierBetaWideRes := callTool("get_class_hierarchy", map[string]any{"id": betaBaseID, "direction": "down", "repo": "*", "format": "json"})
	var hierBetaWideBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(hierBetaWideRes)), &hierBetaWideBody))
	assert.Equal(t, false, hierBetaWideBody["index_complete"])
	hierWideWarn, ok := hierBetaWideBody["index_warning"].(map[string]any)
	require.True(t, ok, "get_class_hierarchy with repo: \"*\" must warn when in-scope alpha is incomplete: %v", hierBetaWideBody)
	assert.Equal(t, "index_incomplete", hierWideWarn["code"])
	assert.Contains(t, hierWideWarn["message"], "alpha")

	// 4. index_health does not report complete.
	health := srv.refreshIndexHealthFileFailures(ctx, map[string]any{"total_detected": 2, "health_score": 100.0})
	assert.Equal(t, false, health["index_complete"])
	assert.Equal(t, "degraded", health["status"])
	if score, ok := health["health_score"].(float64); ok {
		assert.Less(t, score, 100.0)
	}
	assert.Contains(t, health["recommendation"], "index_repository")

	// 5. Remove the trigger and call index_repository again; answers are complete and notice is gone.
	_, err = db.Exec(`DROP TRIGGER block_alpha_nodes`)
	require.NoError(t, err)

	idxRes = callTool("index_repository", map[string]any{"path": "alpha"})
	require.False(t, idxRes.IsError, "index_repository should succeed after trigger removal: %s", toolResultText(idxRes))

	callersAfterRes := callTool("get_callers", map[string]any{"id": alphaSymID, "format": "json"})
	var callersAfterBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(callersAfterRes)), &callersAfterBody))
	assert.NotContains(t, callersAfterBody, "index_warning")
	assert.GreaterOrEqual(t, callersAfterBody["total_edges"], float64(1))

	healthAfter := srv.refreshIndexHealthFileFailures(ctx, map[string]any{"total_detected": 2, "health_score": 100.0})
	assert.Equal(t, true, healthAfter["index_complete"])
	assert.Equal(t, "ready", healthAfter["status"])
}

func TestFailedIndexRepositorySeparateWorkspaceScopes(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "graph.sqlite")
	store, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	alphaDir := filepath.Join(tmp, "alpha")
	gammaDir := filepath.Join(tmp, "gamma")
	require.NoError(t, os.MkdirAll(alphaDir, 0o755))
	require.NoError(t, os.MkdirAll(gammaDir, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "go.mod"), []byte("module example.com/alpha\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(alphaDir, "core.go"), []byte("package alpha\n\nfunc AlphaFn() {}\n"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(gammaDir, "go.mod"), []byte("module example.com/gamma\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gammaDir, "core.go"), []byte("package gamma\n\nfunc GammaFn() {}\n"), 0o644))

	cfgPath := filepath.Join(tmp, "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: alphaDir, Name: "alpha", Workspace: "ws-a"},
			{Path: gammaDir, Name: "gamma", Workspace: "ws-b"},
		},
	}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	searcher := search.NewNull()
	mi := indexer.NewMultiIndexer(store, reg, searcher, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(t.Context()) })

	_, err = mi.TrackRepo(config.RepoEntry{Path: alphaDir, Name: "alpha", Workspace: "ws-a"})
	require.NoError(t, err)
	_, err = mi.TrackRepo(config.RepoEntry{Path: gammaDir, Name: "gamma", Workspace: "ws-b"})
	require.NoError(t, err)

	engine := query.NewEngine(store)
	engine.SetSearch(searcher)
	srv := NewServer(engine, store, mi.GetIndexer("alpha"), nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:  mi,
		ConfigManager: cm,
	})

	callTool := func(name string, args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		tool := srv.mcpServer.GetTool(name)
		require.NotNil(t, tool, "missing tool %s", name)
		req := mcplib.CallToolRequest{}
		req.Params.Name = name
		req.Params.Arguments = args
		res, callErr := tool.Handler(ctx, req)
		require.NoError(t, callErr)
		return res
	}

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
		CREATE TRIGGER block_alpha_nodes
		BEFORE INSERT ON nodes
		WHEN NEW.repo_prefix = 'alpha'
		BEGIN
			SELECT RAISE(ABORT, 'simulated disk full');
		END;
	`)
	require.NoError(t, err)

	idxRes := callTool("index_repository", map[string]any{"path": "alpha"})
	require.True(t, idxRes.IsError)

	// Workspace ws-a gets the incomplete warning for alpha.
	wsARes := callTool("search_symbols", map[string]any{"query": "AlphaFn", "workspace": "ws-a", "format": "json"})
	var wsABody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(wsARes)), &wsABody))
	assert.Equal(t, false, wsABody["index_complete"])
	warnA, ok := wsABody["index_warning"].(map[string]any)
	require.True(t, ok, "ws-a should receive index_warning for alpha: %v", wsABody)
	assert.Contains(t, warnA["message"], "alpha")

	// Workspace ws-b must NOT receive warnings for ws-a's incomplete alpha repo.
	wsBRes := callTool("search_symbols", map[string]any{"query": "GammaFn", "workspace": "ws-b", "format": "json"})
	var wsBBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(wsBRes)), &wsBBody))
	assert.NotContains(t, wsBBody, "index_warning", "ws-b must not get warnings for ws-a")

	// Cross-workspace missing-symbol guidance also respects the handler's admitted scope.
	wsBScope, wsBErr := srv.resolveScopeForRequest(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "get_callers", Arguments: map[string]any{"workspace": "ws-b"}},
	}, IntentReach)
	require.NoError(t, wsBErr)
	missB := srv.symbolNotFoundGuidanceFor(ctx, wsBScope, "missing/file.go::MissingFn")
	assert.NotContains(t, toolResultText(missB), "index_incomplete", "ws-b missing-symbol guidance must not leak ws-a incomplete repo")

	wsAScope, wsAErr := srv.resolveScopeForRequest(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "get_callers", Arguments: map[string]any{"workspace": "ws-a"}},
	}, IntentReach)
	require.NoError(t, wsAErr)
	missA := srv.symbolNotFoundGuidanceFor(ctx, wsAScope, "missing/file.go::MissingFn")
	assert.Contains(t, toolResultText(missA), "index_incomplete", "ws-a missing-symbol guidance must report incomplete alpha")

	// When scope resolution fails, incompleteIndexWarningForRequest returns nil so the original response is kept.
	badReq := mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "search_symbols", Arguments: map[string]any{"workspace": "nonexistent-ws"}},
	}
	assert.Nil(t, srv.incompleteIndexWarningForRequest(ctx, "search_symbols", badReq))
}
