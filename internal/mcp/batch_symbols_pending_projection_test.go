package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

type bulkUnavailableGraph struct {
	*graph.Graph
}

func (bulkUnavailableGraph) BulkQueryIndexesUnavailable() bool { return true }

func setupPendingEditBatchFixture(t *testing.T) (*Server, string) {
	t.Helper()
	selectedProjectionRegistry(t)
	s, root := setupTestServer(t)
	s.SetWatcher(mutationTestWatcher{})

	require.Equal(t, 7, s.graph.GetNode("main.go::main").StartLine)
	require.Equal(t, 11, s.graph.GetNode("main.go::helper").StartLine)

	ack := callTool(t, s, "edit_file", map[string]any{
		"path":       filepath.Join(root, "main.go"),
		"old_string": "func main() {\n\thelper()\n}\n\nfunc helper() {}",
		"new_string": "// shifted\n// two lines\nfunc main() {\n\tSurvivor()\n}\n\nfunc Survivor() {}",
		"format":     "json",
	})
	require.False(t, ack.IsError, "%s", resultText(ack))
	require.NotNil(t, s.graph.GetNode("main.go::helper"), "committed base graph must still hold the removed symbol")
	require.Equal(t, 7, s.graph.GetNode("main.go::main").StartLine, "committed base graph must still hold the old line range")
	return s, root
}

func TestBatchSymbolsPendingProjection_RemovedAndSurviving(t *testing.T) {
	t.Run("json_include_source", func(t *testing.T) {
		s, _ := setupPendingEditBatchFixture(t)
		req := mcplib.CallToolRequest{}
		req.Params.Name = "batch_symbols"
		req.Params.Arguments = map[string]any{
			"ids":            []any{"main.go::helper", "main.go::main", "main.go::NeverExisted"},
			"include_source": true,
			"context_lines":  float64(0),
			"format":         "json",
		}
		res, err := s.wrapToolHandler(s.handleBatchSymbols)(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%s", resultText(res))

		resp := extractTextResult(t, res)
		rows, ok := resp["symbols"].([]any)
		require.True(t, ok)
		require.Len(t, rows, 3)

		removed := rows[0].(map[string]any)
		require.Equal(t, "main.go::helper", removed["id"])
		require.Equal(t, string(ErrCodeSymbolNotFound), removed["error_code"])
		require.Equal(t, "symbol not found: main.go::helper", removed["error"])
		require.Equal(t, removedProjectedSymbolReason, removed["reason"])
		require.Equal(t, []any{"get_file_summary", "search_symbols"}, removed["suggested_tools"])
		require.Contains(t, removed["did_you_mean"], "main.go::Survivor")

		kept := rows[1].(map[string]any)
		require.Equal(t, "main.go::main", kept["id"])
		require.Nil(t, kept["error"])
		require.Nil(t, kept["error_code"])
		require.Equal(t, "func main() {\n\tSurvivor()\n}", kept["source"])
		require.EqualValues(t, 9, kept["start_line"])
		require.EqualValues(t, 11, kept["end_line"])

		unknown := rows[2].(map[string]any)
		require.Equal(t, "main.go::NeverExisted", unknown["id"])
		require.Equal(t, "symbol not found", unknown["error"])
		require.Nil(t, unknown["error_code"])
		require.Nil(t, unknown["reason"])
	})

	t.Run("json_without_source", func(t *testing.T) {
		s, _ := setupPendingEditBatchFixture(t)
		req := mcplib.CallToolRequest{}
		req.Params.Name = "batch_symbols"
		req.Params.Arguments = map[string]any{
			"ids":            []any{"main.go::helper", "main.go::main"},
			"include_source": false,
			"format":         "json",
		}
		res, err := s.wrapToolHandler(s.handleBatchSymbols)(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%s", resultText(res))

		resp := extractTextResult(t, res)
		rows := resp["symbols"].([]any)
		require.Len(t, rows, 2)

		removed := rows[0].(map[string]any)
		require.Equal(t, string(ErrCodeSymbolNotFound), removed["error_code"])
		require.Equal(t, removedProjectedSymbolReason, removed["reason"])
		require.Contains(t, removed["did_you_mean"], "main.go::Survivor")

		kept := rows[1].(map[string]any)
		require.EqualValues(t, 9, kept["start_line"])
		require.EqualValues(t, 11, kept["end_line"])
	})

	t.Run("gcx_format", func(t *testing.T) {
		s, _ := setupPendingEditBatchFixture(t)
		req := mcplib.CallToolRequest{}
		req.Params.Name = "batch_symbols"
		req.Params.Arguments = map[string]any{
			"ids":            []any{"main.go::helper", "main.go::main"},
			"include_source": true,
			"context_lines":  float64(0),
			"format":         "gcx",
		}
		res, err := s.wrapToolHandler(s.handleBatchSymbols)(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%s", resultText(res))

		dec := wire.NewDecoder(strings.NewReader(resultText(res)))
		h, err := dec.Header()
		require.NoError(t, err)
		require.Equal(t, "batch_symbols", h.Tool)
		require.Contains(t, h.Fields, "error_code")
		require.Contains(t, h.Fields, "reason")
		require.Contains(t, h.Fields, "suggested_tools")
		require.Contains(t, h.Fields, "did_you_mean")

		rows, err := dec.All()
		require.NoError(t, err)
		require.Len(t, rows, 2)

		require.Equal(t, "main.go::helper", rows[0]["id"])
		require.Equal(t, string(ErrCodeSymbolNotFound), rows[0]["error_code"])
		require.Equal(t, "symbol not found: main.go::helper", rows[0]["error"])
		require.Equal(t, removedProjectedSymbolReason, rows[0]["reason"])
		require.Equal(t, "get_file_summary,search_symbols", rows[0]["suggested_tools"])
		require.Contains(t, rows[0]["did_you_mean"], "main.go::Survivor")

		require.Equal(t, "main.go::main", rows[1]["id"])
		require.Equal(t, "func main() {\n\tSurvivor()\n}", rows[1]["source"])
		require.Equal(t, "9", rows[1]["start_line"])
		require.Equal(t, "11", rows[1]["end_line"])
		require.Empty(t, rows[1]["error"])
		require.Empty(t, rows[1]["error_code"])
	})

	t.Run("toon_format", func(t *testing.T) {
		s, _ := setupPendingEditBatchFixture(t)
		req := mcplib.CallToolRequest{}
		req.Params.Name = "batch_symbols"
		req.Params.Arguments = map[string]any{
			"ids":            []any{"main.go::helper", "main.go::main"},
			"include_source": true,
			"context_lines":  float64(0),
			"format":         "toon",
		}
		res, err := s.wrapToolHandler(s.handleBatchSymbols)(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%s", resultText(res))

		text := resultText(res)
		require.Contains(t, text, string(ErrCodeSymbolNotFound))
		require.Contains(t, text, removedProjectedSymbolReason)
		require.Contains(t, text, "get_file_summary")
		require.Contains(t, text, "search_symbols")
		require.Contains(t, text, "main.go::Survivor")
		require.Contains(t, text, "Survivor()")
	})
}

func TestBatchSymbolsReadFacadePendingProjection(t *testing.T) {
	s, _ := setupPendingEditBatchFixture(t)
	ctx := WithSessionID(t.Context(), "batch-symbols-facade-pending")

	initFrame := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0"}}}`)
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, initFrame))

	call := func(id int, arguments map[string]any) *mcplib.CallToolResult {
		t.Helper()
		frame, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "read",
				"arguments": arguments,
			},
		})
		require.NoError(t, err)
		reply := s.MCPServer().HandleMessage(ctx, frame)
		require.NotNil(t, reply)
		raw, err := json.Marshal(reply)
		require.NoError(t, err)
		var envelope struct {
			Error  any                    `json:"error"`
			Result *mcplib.CallToolResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(raw, &envelope))
		require.Nil(t, envelope.Error)
		require.NotNil(t, envelope.Result)
		return envelope.Result
	}

	res := call(2, map[string]any{
		"operation": "symbols",
		"target":    map[string]any{"symbols": []string{"main.go::helper", "main.go::main"}},
		"options":   map[string]any{"context_lines": 0},
		"output":    map[string]any{"format": "json"},
	})
	require.False(t, res.IsError, "%s", resultText(res))

	resp := extractTextResult(t, res)
	rows, ok := resp["symbols"].([]any)
	require.True(t, ok)
	require.Len(t, rows, 2)

	removed := rows[0].(map[string]any)
	require.Equal(t, "main.go::helper", removed["id"])
	require.Equal(t, string(ErrCodeSymbolNotFound), removed["error_code"])
	require.Equal(t, "symbol not found: main.go::helper", removed["error"])
	require.Equal(t, removedProjectedSymbolReason, removed["reason"])
	require.Equal(t, []any{"get_file_summary", "search_symbols"}, removed["suggested_tools"])
	require.Contains(t, removed["did_you_mean"], "main.go::Survivor")

	kept := rows[1].(map[string]any)
	require.Equal(t, "main.go::main", kept["id"])
	require.Nil(t, kept["error"])
	require.Equal(t, "func main() {\n\tSurvivor()\n}", kept["source"])
	require.EqualValues(t, 9, kept["start_line"])
	require.EqualValues(t, 11, kept["end_line"])
}

func TestBatchSymbolsPendingProjection_RetriesMovedSource(t *testing.T) {
	selectedProjectionRegistry(t)
	s, root := setupMoveInlineRepo(t, map[string]string{"sample.go": "package sample\nfunc Probe() int { return 0 }\n"})
	s.SetWatcher(mutationTestWatcher{})
	path := filepath.Join(root, "sample.go")
	first := []byte("package sample\nfunc Probe() int { return 1 }\n")
	second := []byte("package sample\nfunc Probe() int { return 2 }\n")
	require.Equal(t, len(first), len(second))
	require.NoError(t, os.WriteFile(path, first, 0o600))

	var changed atomic.Bool
	actual := func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		var err error
		ctx, err = s.ensureProjected(ctx, []string{"sample.go"})
		if err != nil {
			return nil, err
		}
		if changed.CompareAndSwap(false, true) {
			info, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, second, 0o600); err != nil {
				return nil, err
			}
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				return nil, err
			}
		}
		return s.handleBatchSymbols(ctx, req)
	}

	req := mcplib.CallToolRequest{}
	req.Params.Name = "batch_symbols"
	req.Params.Arguments = map[string]any{
		"ids":            []any{"sample.go::Probe"},
		"include_source": true,
		"context_lines":  float64(0),
		"format":         "json",
	}
	res, err := s.wrapToolHandler(actual)(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "%s", resultText(res))

	resp := extractTextResult(t, res)
	rows := resp["symbols"].([]any)
	require.Len(t, rows, 1)
	row := rows[0].(map[string]any)
	require.Equal(t, "func Probe() int { return 2 }", row["source"])
}

func TestBatchSymbolsPendingProjection_DeferralAndBulkAdmission(t *testing.T) {
	t.Run("deferred_projection_returns_file_view_pending", func(t *testing.T) {
		s, _ := setupTestServer(t)
		ctx := withRequestProjectionFacts(t.Context())
		markRequestProjectionDeferred(ctx, "main.go", "external_write")

		req := mcplib.CallToolRequest{}
		req.Params.Name = "batch_symbols"
		req.Params.Arguments = map[string]any{
			"ids":    []any{"main.go::AddedAfterDeferral"},
			"format": "json",
		}
		res, err := s.handleBatchSymbols(ctx, req)
		require.NoError(t, err)
		requireReadFreshnessContract(t, res, string(ErrCodeFileViewPending))
	})

	t.Run("bulk_query_indexes_unavailable_returns_repo_loading", func(t *testing.T) {
		s, _ := setupTestServer(t)
		base, ok := s.graph.(*graph.Graph)
		require.True(t, ok)
		s.graph = bulkUnavailableGraph{Graph: base}

		req := mcplib.CallToolRequest{}
		req.Params.Name = "batch_symbols"
		req.Params.Arguments = map[string]any{
			"ids":    []any{"main.go::MissingDuringBulkLoad"},
			"format": "json",
		}
		res, err := s.handleBatchSymbols(t.Context(), req)
		require.NoError(t, err)
		require.True(t, res.IsError, "%s", resultText(res))
		var body StructuredError
		require.NoError(t, json.Unmarshal([]byte(resultText(res)), &body))
		require.Equal(t, ErrCodeRepoLoading, body.ErrorCode)
		require.True(t, body.Retriable)
	})
}
