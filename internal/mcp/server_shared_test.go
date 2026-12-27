package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"

	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/config"
)

func setupTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	return setupTestServerWithRegistry(t, testRegistry())
}

func setupTestServerWithRegistry(t *testing.T, reg *parser.Registry) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	// Fixture deliberately has zero external imports so the
	// resolver's attributeGoExternalCalls pass doesn't auto-add a
	// `module::go:*` node — that lets the external-calls analyser
	// tests assert on an exact set of manually-added modules.
	_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte(`package main

type Config struct {
	Port int
}

func main() {
	helper()
}

func helper() {}
`), 0o644)

	g := graph.New()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	// Timed-out projections can retain extraction leases after their caller returns.
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)
	// An edit answers before its reindex ends. The reindex holds the topology
	// gate of the whole process, so it must not reach into the next test: one
	// that waits for the gate in a synctest bubble is reported as a deadlock.
	t.Cleanup(srv.DrainBackground)
	srv.RunAnalysis()
	return srv, dir
}

func callTool(t *testing.T, srv *Server, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args

	result, err := findAndCallHandler(srv, name, context.Background(), req)
	require.NoError(t, err)
	return result
}

// findAndCallHandler dispatches a tool call by name via the registered handlers.
// Since MCPServer doesn't expose handlers directly, we recreate the request flow.
func findAndCallHandler(srv *Server, name string, ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	// Map tool names to handlers.
	handlers := map[string]func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error){
		"graph_stats":           srv.handleGraphStats,
		"search_symbols":        srv.handleSearchSymbols,
		"get_symbol":            srv.handleGetSymbol,
		"get_file_summary":      srv.handleGetFileSummary,
		"get_dependencies":      srv.handleGetDependencies,
		"get_dependents":        srv.handleGetDependents,
		"get_call_chain":        srv.handleGetCallChain,
		"get_callers":           srv.handleGetCallers,
		"find_implementations":  srv.handleFindImplementations,
		"find_overrides":        srv.handleFindOverrides,
		"get_class_hierarchy":   srv.handleGetClassHierarchy,
		"find_usages":           srv.handleFindUsages,
		"get_cluster":           srv.handleGetCluster,
		"get_editing_context":   srv.handleGetEditingContext,
		"find_import_path":      srv.handleFindImportPath,
		"explain_change_impact": srv.handleEnhancedChangeImpact,
		"get_recent_changes":    srv.handleGetRecentChanges,
		"get_symbol_source":     srv.handleGetSymbolSource,
		"batch_symbols":         srv.handleBatchSymbols,
		"smart_context":         srv.handleSmartContext,
		"plan_turn":             srv.handlePlanTurn,
		"get_repo_outline":      srv.handleGetRepoOutline,
		"suggest_queries":       srv.handleSuggestQueries,
		"search_text":           srv.handleSearchText,
		"find_files":            srv.handleFindFiles,
		"get_untested_symbols":  srv.handleGetUntestedSymbols,
		"winnow_symbols":        srv.handleWinnowSymbols,
		"edit_file":             srv.handleEditFile,
		"edit_symbol":           srv.handleEditSymbol,
		"write_file":            srv.handleWriteFile,
		"read_file":             srv.handleReadFile,
		"move_symbol":           srv.handleMoveSymbol,
		"inline_symbol":         srv.handleInlineSymbol,
		"rename_symbol":         srv.handleRenameSymbol,
		"flow_between":          srv.handleFlowBetween,
		"taint_paths":           srv.handleTaintPaths,
		"walk_graph":            srv.handleWalkGraph,
		"context_closure":       srv.handleContextClosure,
		"graph_query":           srv.handleGraphQuery,
		"nav":                   srv.handleNav,
		"find_declaration":      srv.handleFindDeclaration,
	}
	h, ok := handlers[name]
	if !ok {
		return mcplib.NewToolResultError("unknown tool: " + name), nil
	}
	return h(ctx, req)
}
