package mcp

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func acknowledgedCanonicalFile(t *testing.T) (*Server, string, *projectionEntry, []byte) {
	t.Helper()
	s, _, path := canonicalPromotionReadFixture(t)
	return acknowledgedCanonicalFileOnFixture(t, s, path)
}

// Reuse the exact held-ACK protocol after a caller prepares its real watcher.
func acknowledgedCanonicalFileOnFixture(t *testing.T, s *Server, path string) (*Server, string, *projectionEntry, []byte) {
	t.Helper()
	pending := make(chan indexer.MutationResult)
	var receipt *mutationReceipt
	t.Cleanup(func() {
		close(pending)
		if receipt != nil {
			select {
			case <-receipt.done:
			case <-time.After(3 * time.Second):
				t.Error("owned held ticket did not join")
			}
		}
	})
	s.SetWatcher(mutationTestWatcher{done: pending})
	ack, err := s.runAcknowledgedEdit(t.Context(), makeReq("edit_file", map[string]any{
		"path": path, "old_string": "func Target() int { return 1 }",
		"new_string": "func Target() int {\n\tvalue := 7\n\treturn value\n}", "format": "json",
	}), s.handleEditFile)
	require.NoError(t, err)
	require.False(t, ack.IsError, resultText(ack))
	fields := extractTextResult(t, ack)
	require.Equal(t, "local", fields["ack_mode"])
	require.Equal(t, "committed", fields["disk_status"])
	value, found := s.mutationReceipts.Load(fields["reindex_receipt"].(string))
	require.True(t, found)
	receipt = value.(*mutationReceipt)
	entry := liveEntry(pendingFileProjections, path)
	require.NotNil(t, entry)
	require.Positive(t, entry.commitSeq)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return s, path, entry, raw
}

func requireCanonicalDefinitionRows(t *testing.T, tool string, result *mcplib.CallToolResult, raw []byte) {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError, resultText(result))
	field := "nodes"
	if tool == "get_editing_context" {
		field = "defines"
	}
	rows, ok := extractTextResult(t, result)[field].([]any)
	require.True(t, ok)
	byID := make(map[string]map[string]any)
	for _, value := range rows {
		row := value.(map[string]any)
		byID[row["id"].(string)] = row
	}
	files := token.NewFileSet()
	parsed, err := goparser.ParseFile(files, "main.go", raw, 0)
	require.NoError(t, err)
	functions := 0
	for _, declaration := range parsed.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok {
			continue
		}
		functions++
		row := byID["main.go::"+function.Name.Name]
		require.NotNil(t, row, "local definitions cannot substitute for the required function")
		require.Equal(t, function.Name.Name, row["name"])
		require.Equal(t, "function", row["kind"])
		require.Equal(t, float64(files.Position(function.Pos()).Line), row["start_line"])
		if tool == "get_file_summary" {
			require.Equal(t, float64(files.Position(function.End()).Line), row["end_line"])
		}
	}
	require.Equal(t, 2, functions, "the independent source oracle includes target and shifted neighbor")
}
