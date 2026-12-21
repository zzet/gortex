package mcp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
	"go.uber.org/zap"
)

func snapshotRegisteredCall(t *testing.T, s *Server, ctx context.Context, id int, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	result, err := externalVersionRegisteredCall(s, ctx, id, name, args)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

func snapshotEditArgs(path, old, replacement string) map[string]any {
	return map[string]any{"operation": "file", "target": map[string]any{"file": path}, "old_string": old, "new_string": replacement, "output": map[string]any{"format": "json"}}
}

// The retained first Linux wire call is search/symbols on facade-v1/hide,
// negotiated before initialize. Keep that profile for every ACK and read in
// this connection, instead of borrowing a legacy all/defer fixture.
func snapshotFacadeFixture(t *testing.T) (*Server, *searchMetadataPoolStore, context.Context, string, *projectionEntry) {
	t.Helper()
	selectedProjectionRegistry(t)
	require.True(t, tokens.EncoderReady())
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package probe\n\nfunc TargetBefore() int { return 1 }\n\nfunc NeighborBefore() int { return 2 }\n"), 0o600))
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "snapshot-search.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	backend := &searchMetadataPoolStore{Store: sql}
	idx := newProjectionTestIndexer(t, backend)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(backend), backend, idx, nil, zap.NewNop(), nil)
	s.editAckMode = config.EditAckLocal
	pending := make(chan indexer.MutationResult)
	s.SetWatcher(mutationTestWatcher{done: pending})
	t.Cleanup(func() { close(pending) })
	const session = "snapshot-search-facade"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	ctx := s.WithClientSession(WithSessionID(t.Context(), session), session)
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	require.NotNil(t, s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"gortex-load","version":"1"}}}`)))
	s.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	ack := snapshotRegisteredCall(t, s, ctx, 10, "edit", snapshotEditArgs(path, "TargetBefore", "Target"))
	require.False(t, ack.IsError, resultText(ack))
	fields := extractTextResult(t, ack)
	require.Equal(t, "local", fields["ack_mode"])
	require.Equal(t, true, fields["readback_exact"])
	entry := liveEntry(pendingFileProjections, path)
	require.NotNil(t, entry)
	require.Positive(t, entry.commitSeq)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), fields["content_sha256"])
	require.Nil(t, sql.GetNode("main.go::Target"), "canonical publication must remain held")
	return s, backend, ctx, path, entry
}

func snapshotSearchArgs() map[string]any {
	return map[string]any{"operation": "symbols", "query": "Target", "options": map[string]any{"limit": 10000, "max_bytes": 0, "query_class": "symbol", "expand": "off", "max_per_file": 0}, "output": map[string]any{"format": "json", "max_bytes": 0}}
}

func snapshotTargetRows(t *testing.T, result *mcplib.CallToolResult) []any {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError, resultText(result))
	rows, ok := extractTextResult(t, result)["results"].([]any)
	require.True(t, ok)
	found := 0
	for _, raw := range rows {
		row, ok := raw.(map[string]any)
		require.True(t, ok)
		require.NotEqual(t, "main.go::TargetBefore", row["id"], "canonical rows for the projected file must stay masked")
		if row["id"] == "main.go::Target" {
			found++
			require.Equal(t, "main.go", row["file_path"])
			require.Equal(t, float64(3), row["start_line"])
		}
	}
	require.Equal(t, 1, found, "the acknowledged distinct symbol must be present exactly once")
	return rows
}

func snapshotPhysicalTarget(t *testing.T, path string) [32]byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, path, raw, 0)
	require.NoError(t, err)
	found := 0
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "Target" {
			found++
			require.Equal(t, 3, positions.Position(fn.Pos()).Line)
		}
	}
	require.Equal(t, 1, found, "actual post-peer physical bytes still contain the queried distinct symbol")
	return sha256.Sum256(raw)
}
