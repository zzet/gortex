package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFacadeEditReportsPublicArguments(t *testing.T) {
	srv, _ := setupTestServer(t)
	call := facadeFrameCaller(t, srv, WithSessionID(t.Context(), "edit-arguments"))
	file := map[string]any{"file": "main.go"}
	symbol := map[string]any{"symbol": "main.go::main"}
	for i, tt := range []struct {
		name  string
		args  map[string]any
		field string
	}{
		{"missing file", map[string]any{"operation": "file", "match": "old", "replacement": "new"}, "target.file"},
		{"missing match", map[string]any{"operation": "file", "target": file, "replacement": "new"}, "match"},
		{"missing replacement", map[string]any{"operation": "file", "target": file, "match": "old"}, "replacement"},
		{"missing symbol", map[string]any{"operation": "symbol", "match": "old", "replacement": "new"}, "target.symbol"},
		{"missing symbol match", map[string]any{"operation": "symbol", "target": symbol, "replacement": "new"}, "match"},
		{"missing symbol replacement", map[string]any{"operation": "symbol", "target": symbol, "match": "old"}, "replacement"},
		{"missing write target", map[string]any{"operation": "write", "content": ""}, "target.file"},
		{"missing write content", map[string]any{"operation": "write", "target": file}, "content"},
		{"missing changes", map[string]any{"operation": "batch"}, "changes"},
		{"execution key missing", map[string]any{"operation": "batch", "changes": []any{map[string]any{"op": "edit_file", "path": "main.go", "old_string": "old", "new_string": "new"}}}, "options.transaction_id"},
		{"explicit status", map[string]any{"operation": "batch", "options": map[string]any{"status_only": true}}, "options.transaction_id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := call(i+2, "edit", tt.args)
			require.True(t, result.IsError)
			var out StructuredError
			require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &out))
			require.Equal(t, ErrCodeInvalidArgument, out.ErrorCode)
			require.Contains(t, out.Message, tt.field)
			require.Equal(t, tt.field, out.Data["field"])
		})
	}

	result := call(20, "edit", map[string]any{"operation": "batch", "target": file})
	require.True(t, result.IsError)
	var out StructuredError
	require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &out))
	require.Contains(t, out.Message, "does not accept target.file")
	require.Equal(t, "unsupported_target", out.Data["reason"])

	preview := call(21, "edit", map[string]any{
		"operation": "file", "target": file, "old_string": "\tPort int\n", "new_string": "", "dry_run": true,
	})
	require.False(t, preview.IsError, "a compatibility spelling may supply an empty replacement: %s", toolResultText(preview))
	lookup := call(22, "edit", map[string]any{"operation": "batch", "options": map[string]any{"transaction_id": "missing-transaction"}})
	require.Contains(t, toolResultText(lookup), `transaction "missing-transaction" not found`)
}

func TestFacadeEditBatchSchemaAllowsStatusLookup(t *testing.T) {
	srv, _ := setupTestServer(t)
	spec, ok := srv.facades.operation("edit", "batch")
	require.True(t, ok)
	schema := facadeSchemaMapForTest(t, srv.facadeCapability(spec, true)["input_schema"])
	changes := []any{map[string]any{"op": "edit_file", "path": "main.go", "old_string": "old", "new_string": "new"}}
	status := map[string]any{"transaction_id": "some-transaction"}
	for _, args := range []map[string]any{
		{"operation": "batch", "changes": changes, "dry_run": true},
		{"operation": "batch", "options": status},
		{"operation": "batch", "changes": changes, "options": status},
	} {
		require.NoError(t, validateFacadeSchema(schema, args, "$"))
	}
	require.Error(t, validateFacadeSchema(schema, map[string]any{"operation": "batch"}, "$"))
	require.Error(t, validateFacadeSchema(schema, map[string]any{"operation": "batch", "changes": changes}, "$"))
	require.Error(t, validateFacadeSchema(schema, map[string]any{"operation": "batch", "changes": changes, "options": map[string]any{"status_only": true}}, "$"))
	t.Run("blank status IDs", func(t *testing.T) {
		for _, id := range []string{"", " \t\r\n", "\u0085\u00a0\u2003"} {
			options := map[string]any{"transaction_id": id}
			statusArgs := map[string]any{"operation": "batch", "options": options}
			require.Error(t, validateFacadeSchema(schema, statusArgs, "$"), "implicit status for %q", id)
			require.Error(t, validateFacadeSchema(schema, map[string]any{"operation": "batch", "changes": changes, "options": options}, "$"), "execute with %q", id)
			options["status_only"] = true
			require.Error(t, validateFacadeSchema(schema, statusArgs, "$"), "explicit status for %q", id)
		}
	})
	t.Run("siblings still apply", func(t *testing.T) {
		statusArgs := map[string]any{"operation": "batch", "options": status, "path": "main.go"}
		require.ErrorContains(t, validateFacadeSchema(schema, statusArgs, "$"), `undeclared property "path"`)
		executeArgs := map[string]any{"operation": "batch", "changes": changes, "options": status, "dry_run": "true"}
		require.ErrorContains(t, validateFacadeSchema(schema, executeArgs, "$"), "expected boolean")
	})
}
