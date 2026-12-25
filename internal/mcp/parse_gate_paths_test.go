//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/parser"
)

// Every write path refuses an edit that leaves a parseable file broken, as
// edit.file does.
func TestParseGateCoversEveryEditPath(t *testing.T) {
	broken := "func Target() {}\nfunc broken( {\n"
	for name, args := range map[string]map[string]any{
		"file": {"operation": "file", "target": map[string]any{"file": "target.go"},
			"match": "func Target() {}\n", "replacement": broken},
		"batch": {"operation": "batch", "changes": []any{map[string]any{
			"op": "edit_file", "path": "target.go", "old_string": "func Target() {}\n", "new_string": broken}}},
		"symbol": {"operation": "symbol", "target": map[string]any{"symbol": "target.go::Target"},
			"match": "func Target() {}", "replacement": "func Target() {\n\tif {\n}"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, file, _ := setupOverlayServer(t)
			before, err := os.ReadFile(file)
			require.NoError(t, err)
			args["output"] = map[string]any{"format": "json"}
			res, err := s.handleFacade(t.Context(), "edit", makeReq("edit", args))
			require.NoError(t, err)
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, string(before), string(after), "file changed on disk; reply: %s", toolResultText(res))
			text := toolResultText(res)
			if name == "batch" {
				// A batch reports every refusal as an aborted transaction receipt.
				require.Contains(t, text, `"status":"aborted"`)
				require.Contains(t, text, `"disk_status":"unchanged"`)
			} else {
				require.True(t, res.IsError, text)
			}
			require.Contains(t, text, "parse gate: writing target.go would introduce")
		})
	}
}

// allow_parse_errors still lets each path write and says so in the reply, and
// moving a file that is already broken is not refused: the move adds no parse
// errors.
func TestParseGateOverrideAndMoves(t *testing.T) {
	broken := "func Target() {}\nfunc broken( {\n"
	for name, args := range map[string]map[string]any{
		"batch": {"operation": "batch", "options": map[string]any{"allow_parse_errors": true}, "changes": []any{map[string]any{
			"op": "edit_file", "path": "target.go", "old_string": "func Target() {}\n", "new_string": broken}}},
		"symbol": {"operation": "symbol", "target": map[string]any{"symbol": "target.go::Target"}, "options": map[string]any{"allow_parse_errors": true},
			"match": "func Target() {}", "replacement": "func Target() {\n\tif {\n}"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, file, _ := setupOverlayServer(t)
			before, err := os.ReadFile(file)
			require.NoError(t, err)
			args["output"] = map[string]any{"format": "json"}
			res, err := s.handleFacade(t.Context(), "edit", makeReq("edit", args))
			require.NoError(t, err)
			require.False(t, res.IsError, toolResultText(res))
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			require.NotEqual(t, string(before), string(after))
			var reply struct {
				ParseGate json.RawMessage `json:"parse_gate"`
			}
			require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &reply), toolResultText(res))
			gate := string(reply.ParseGate)
			if name == "batch" {
				require.Contains(t, gate, `"path":"target.go"`)
			}
			require.Contains(t, gate, `"overridden":true`)
		})
	}

	t.Run("clean batch", func(t *testing.T) {
		s, _, _, _ := setupOverlayServer(t)
		res, err := s.handleFacade(t.Context(), "edit", makeReq("edit", map[string]any{
			"operation": "batch", "options": map[string]any{"allow_parse_errors": true}, "output": map[string]any{"format": "json"},
			"changes": []any{map[string]any{"op": "edit_file", "path": "target.go", "old_string": "func Target() {}", "new_string": "func Target() { _ = 1 }"}}}))
		require.NoError(t, err)
		text := toolResultText(res)
		require.Contains(t, text, `"status":"committed"`)
		require.NotContains(t, text, "parse_gate", "only files the override let through are listed")
	})

	t.Run("move", func(t *testing.T) {
		s, dir, _, _ := setupOverlayServer(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "old.go"), []byte("package main\n\nfunc broken( {\n"), 0o644))
		res, err := s.handleFacade(t.Context(), "edit", makeReq("edit", map[string]any{"operation": "batch", "changes": []any{
			map[string]any{"op": "move_file", "source": "old.go", "destination": "moved.go"}}}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		require.FileExists(t, filepath.Join(dir, "moved.go"))
	})
}

// A refused batch blames the item that breaks the file, not the first item,
// and writes neither file.
func TestBatchParseGateBlamesTheBreakingItem(t *testing.T) {
	s, dir, _, _ := setupOverlayServer(t)
	callerBefore, err := os.ReadFile(filepath.Join(dir, "caller.go"))
	require.NoError(t, err)
	res, err := s.handleFacade(t.Context(), "edit", makeReq("edit", map[string]any{
		"operation": "batch", "output": map[string]any{"format": "json"}, "changes": []any{
			map[string]any{"op": "edit_file", "path": "caller.go", "old_string": "func Caller() {", "new_string": "func Caller2() {"},
			map[string]any{"op": "edit_file", "path": "target.go", "old_string": "func Target() {}\n", "new_string": "func Target() {}\nfunc broken( {\n"},
		}}))
	require.NoError(t, err)
	var receipt struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Results []struct {
			Path   string `json:"path"`
			Status string `json:"status"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &receipt), toolResultText(res))
	require.Equal(t, "aborted", receipt.Status)
	require.Len(t, receipt.Results, 2)
	require.Equal(t, "skipped", receipt.Results[0].Status)
	require.Equal(t, "target.go", receipt.Results[1].Path)
	require.Equal(t, "failed", receipt.Results[1].Status)
	require.Contains(t, receipt.Error, "new transaction_id")
	callerAfter, err := os.ReadFile(filepath.Join(dir, "caller.go"))
	require.NoError(t, err)
	require.Equal(t, string(callerBefore), string(callerAfter))
}

// A gated batch reuses the projection's parse: a clean one-file batch parses
// once, as it does with the gate overridden. Not parallel: the parse counter
// is process-wide.
func TestBatchParseGateParsesOnce(t *testing.T) {
	srv, _ := setupTestServer(t)
	t.Cleanup(srv.DrainBackground) // the batches settle their journals
	srv.SetWatcher(mutationTestWatcher{})
	edit := func(oldString, newString string, options map[string]any) uint64 {
		t.Helper()
		before := parser.ParseCount()
		res, err := srv.handleFacade(t.Context(), "edit", makeReq("edit", map[string]any{
			"operation": "batch", "options": options, "output": map[string]any{"format": "json"},
			"changes": []any{map[string]any{"op": "edit_file", "path": "main.go", "old_string": oldString, "new_string": newString}}}))
		require.NoError(t, err)
		require.Contains(t, toolResultText(res), `"status":"committed"`)
		return parser.ParseCount() - before
	}
	require.EqualValues(t, 1, edit("func helper() {}", "func helper() { _ = 1 }", nil), "the gate reuses the projection parse")
	require.EqualValues(t, 1, edit("func helper() { _ = 1 }", "func helper() {}", map[string]any{"allow_parse_errors": true}))
}
