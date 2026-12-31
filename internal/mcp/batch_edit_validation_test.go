//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func unmarshalBatchEditError(t *testing.T, result *mcpgo.CallToolResult) map[string]any {
	t.Helper()
	require.True(t, result.IsError)
	require.NotEmpty(t, result.Content)
	text, ok := result.Content[0].(mcpgo.TextContent)
	require.True(t, ok, "expected TextContent, got %T", result.Content[0])
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(text.Text), &payload))
	return payload
}

func TestParseBatchEditsInfersCompleteLegacyShapes(t *testing.T) {
	branches := batchEditItemsSchema()["oneOf"].([]any)
	fileRequired := branches[1].(map[string]any)["required"].([]any)
	require.NotContains(t, fileRequired, "op", "schema must admit the same complete legacy file shape as the runtime")

	structured, err := parseBatchEdits([]any{map[string]any{
		"path": "a.go", "old_string": "before", "new_string": "",
	}})
	require.NoError(t, err)
	require.Len(t, structured, 1)
	require.Equal(t, "edit_file", structured[0].Op)

	legacy, err := parseBatchEdits(`[{"id":"pkg/a.go::A","old_source":"before","new_source":""}]`)
	require.NoError(t, err)
	require.Len(t, legacy, 1)
	require.Equal(t, "edit_symbol", legacy[0].Op)
}

func TestParseBatchEditsAcceptsExplicitLifecycleShapes(t *testing.T) {
	const digest = "0000000000000000000000000000000000000000000000000000000000000000"
	branches := batchEditItemsSchema()["oneOf"].([]any)
	for _, index := range []int{2, 3, 4} {
		required := branches[index].(map[string]any)["required"].([]any)
		require.Contains(t, required, "op", "lifecycle operations must be explicitly discriminated")
	}

	items, err := parseBatchEdits([]any{
		map[string]any{
			"op": "move_file", "source": "old.txt", "destination": "new.txt",
			"expected_sha256": digest,
		},
		map[string]any{"op": "delete_file", "path": "obsolete.txt"},
	})
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, "move_file", items[0].Op)
	require.Equal(t, "old.txt", items[0].SourcePath)
	require.Equal(t, "new.txt", items[0].DestinationPath)
	require.Equal(t, digest, items[0].ExpectedSHA256)
	require.Equal(t, "delete_file", items[1].Op)
	require.Equal(t, "obsolete.txt", items[1].Path)
}

func TestParseBatchEditsRejectsUnknownOpInLegacyJSONString(t *testing.T) {
	_, err := parseBatchEdits(`[{"op":"replace_file","path":"a.go","old_string":"before","new_string":"after"}]`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "edits[0]")
	require.Contains(t, err.Error(), `unknown op "replace_file"`)
	require.Contains(t, err.Error(), "edit_file, edit_symbol")
}

func TestParseBatchEditsRejectsAmbiguousAndIncompleteShapes(t *testing.T) {
	for _, test := range []struct {
		name string
		item map[string]any
		want string
	}{
		{
			name: "mixed",
			item: map[string]any{
				"path": "a.go", "old_string": "before", "new_string": "after",
				"id": "pkg/a.go::A", "old_source": "before", "new_source": "after",
			},
			want: "mixes edit_file and edit_symbol fields",
		},
		{
			name: "incomplete-file",
			item: map[string]any{"old_string": "before", "new_string": "after"},
			want: "incomplete edit_file shape",
		},
		{
			name: "unrecognized-alias",
			item: map[string]any{"file": "a.go"},
			want: "does not match a supported batch edit shape",
		},
		{
			name: "lifecycle-without-discriminator",
			item: map[string]any{"source": "old.txt", "destination": "new.txt"},
			want: "move_file and delete_file require an explicit op",
		},
		{
			name: "mixed-lifecycle",
			item: map[string]any{
				"op": "move_file", "source": "old.txt", "destination": "new.txt", "path": "other.txt",
			},
			want: "mixes fields from multiple batch edit operations",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseBatchEdits([]any{test.item})
			require.Error(t, err)
			require.Contains(t, err.Error(), "edits[0]")
			require.Contains(t, err.Error(), test.want)
			require.Contains(t, err.Error(), `{"op":"edit_file"`)
			require.Contains(t, err.Error(), `{"op":"edit_symbol"`)
		})
	}
}

func TestBatchEditUnknownDiscriminatorIsStructuredAndWritesNothing(t *testing.T) {
	srv, root := setupTestServer(t)
	path := filepath.Join(root, "batch-invalid-op.txt")
	require.NoError(t, os.WriteFile(path, []byte("alpha beta\n"), 0o644))

	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"edits": []any{
			map[string]any{
				"op": "edit_file", "path": path,
				"old_string": "alpha", "new_string": "ALPHA",
			},
			map[string]any{
				"op": "replace_file", "path": path,
				"old_string": "beta", "new_string": "BETA",
			},
		},
	}
	result, err := srv.handleBatchEdit(context.Background(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	payload := unmarshalBatchEditError(t, result)
	require.Equal(t, "invalid_argument", payload["error_code"])
	require.Contains(t, payload["message"], `unknown op "replace_file"`)
	data := payload["data"].(map[string]any)
	require.Equal(t, float64(1), data["item_index"])
	require.ElementsMatch(t, []any{"edit_file", "edit_symbol", "create_file", "move_file", "delete_file"}, data["accepted_values"])
	require.Len(t, data["accepted_shapes"], 5)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "alpha beta\n", string(content), "invalid item must reject the whole batch before the first write")
}

func TestFacadeEditBatchRejectsNestedFileSelector(t *testing.T) {
	srv, root := setupTestServer(t)
	srv.facades.capture(mcpgo.NewTool("batch_edit"), srv.handleBatchEdit)
	path := filepath.Join(root, "facade-invalid-shape.txt")
	require.NoError(t, os.WriteFile(path, []byte("before\n"), 0o644))

	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"operation": "batch",
		"options":   map[string]any{"transaction_id": "invalid-nested-target"},
		"changes": []any{map[string]any{
			"target":     map[string]any{"file": path},
			"old_string": "before", "new_string": "after",
		}},
	}
	result, err := srv.handleFacade(context.Background(), "edit", req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	payload := unmarshalBatchEditError(t, result)
	require.Equal(t, "invalid_argument", payload["error_code"])
	require.Contains(t, payload["message"], "edits[0]")
	require.Contains(t, payload["message"], "incomplete edit_file shape")

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "before\n", string(content))
}

func TestFacadeEditChangesItemsSchemaHasTypedProperties(t *testing.T) {
	definition := facadeToolDefinition("edit")
	changes, ok := definition.InputSchema.Properties["changes"].(map[string]any)
	require.True(t, ok, "edit must publish a changes property")
	items, ok := changes["items"].(map[string]any)
	require.True(t, ok, "changes.items must be a schema object")
	require.Equal(t, "object", items["type"])
	require.Equal(t, false, items["additionalProperties"], "changes.items must close undeclared properties")

	props, ok := items["properties"].(map[string]any)
	require.True(t, ok, "changes.items must declare typed properties so strict serializers do not drop item fields")

	// Every property declared by any branch of batchEditItemsSchema() must be
	// present with the exact same JSON type.
	expectedProps := map[string]string{
		"op":              "string",
		"path":            "string",
		"old_string":      "string",
		"new_string":      "string",
		"replace_all":     "boolean",
		"content":         "string",
		"id":              "string",
		"old_source":      "string",
		"new_source":      "string",
		"source":          "string",
		"destination":     "string",
		"expected_sha256": "string",
	}
	require.Len(t, props, len(expectedProps), "changes.items properties must match every batchEditItem field exactly")
	for field, wantType := range expectedProps {
		raw, exists := props[field]
		require.True(t, exists, "changes.items missing property %q", field)
		propSchema, ok := raw.(map[string]any)
		require.True(t, ok, "property %q must be an object schema", field)
		require.Equal(t, wantType, propSchema["type"], "property %q type mismatch", field)
	}

	opSchema := props["op"].(map[string]any)
	require.ElementsMatch(t, []string{"edit_file", "edit_symbol", "create_file", "move_file", "delete_file"}, opSchema["enum"])

	// Union of legacy batchEditItemsSchema oneOf branches must match props 1:1.
	legacyProps := map[string]bool{}
	for _, rawBranch := range batchEditItemsSchema()["oneOf"].([]any) {
		branch := rawBranch.(map[string]any)
		for field := range branch["properties"].(map[string]any) {
			legacyProps[field] = true
		}
	}
	require.Len(t, legacyProps, len(props))
	for field := range legacyProps {
		require.Contains(t, props, field, "changes.items omitted legacy batch_edit property %q", field)
	}

	// capabilities(domain:"edit", operation:"batch", detail:"schema") must
	// mirror the typed items schema and validate all supported op shapes.
	srv, _ := setupTestServer(t)
	srv.facades.capture(mcpgo.NewTool("batch_edit"), srv.handleBatchEdit)
	capReq := mcpgo.CallToolRequest{}
	capReq.Params.Arguments = map[string]any{"domain": "edit", "operation": "batch", "detail": "schema"}
	capRes, err := srv.handleCapabilities(context.Background(), capReq)
	require.NoError(t, err)
	capPayload := unmarshalResult(t, capRes)
	capSchema := facadeSchemaMapForTest(t, capPayload["input_schema"])
	capItems := capSchema["properties"].(map[string]any)["changes"].(map[string]any)["items"].(map[string]any)
	require.Contains(t, capItems, "properties")
	require.Equal(t, false, capItems["additionalProperties"])

	staticSchema := facadeSchemaMapForTest(t, definition.InputSchema)
	for _, validItem := range []map[string]any{
		{"op": "edit_file", "path": "a.go", "old_string": "a", "new_string": "b", "replace_all": true},
		{"path": "a.go", "old_string": "a", "new_string": "b"},
		{"op": "edit_symbol", "id": "a.go::Foo", "old_source": "a", "new_source": "b"},
		{"id": "a.go::Foo", "old_source": "a", "new_source": "b"},
		{"op": "move_file", "source": "a.go", "destination": "b.go", "expected_sha256": "0123"},
		{"op": "delete_file", "path": "a.go", "expected_sha256": "0123"},
	} {
		args := map[string]any{"operation": "batch", "changes": []any{validItem}}
		require.NoError(t, validateFacadeSchema(staticSchema, args, "$"), "valid item rejected by static schema: %#v", validItem)
		require.NoError(t, validateFacadeSchema(capSchema, args, "$"), "valid item rejected by capability schema: %#v", validItem)
	}
	for _, invalidItem := range []map[string]any{
		{"op": "replace_file", "path": "a.go", "old_string": "a", "new_string": "b"},
		{"op": "edit_file", "path": "a.go", "old_string": "a", "new_string": "b", "replace_all": "true"},
		{"file": "a.go", "old_string": "a", "new_string": "b"},
	} {
		args := map[string]any{"operation": "batch", "changes": []any{invalidItem}}
		require.Error(t, validateFacadeSchema(staticSchema, args, "$"), "invalid item accepted by static schema: %#v", invalidItem)
	}
}

func TestBatchEditEmptyAndNullChangesNameTransportDropAndWriteNothing(t *testing.T) {
	srv, root := setupTestServer(t)
	srv.facades.capture(mcpgo.NewTool("batch_edit"), srv.handleBatchEdit)
	path := filepath.Join(root, "batch-null-guard.txt")
	require.NoError(t, os.WriteFile(path, []byte("before\n"), 0o644))

	validItem := map[string]any{
		"op": "edit_file", "path": path, "old_string": "before", "new_string": "after",
	}

	cases := []struct {
		name           string
		args           map[string]any
		wantSubstrings []string
		wantItemIndex  *float64
	}{
		{
			name:           "empty slice",
			args:           map[string]any{"operation": "batch", "changes": []any{}},
			wantSubstrings: []string{"empty", "dropped in transit", "tool-call serializer", `edit(operation:"file")`, "edit_file", "write_file"},
		},
		{
			name:           "empty legacy json string",
			args:           map[string]any{"operation": "batch", "changes": "[]"},
			wantSubstrings: []string{"empty", "dropped in transit", "tool-call serializer", `edit(operation:"file")`},
		},
		{
			name:           "empty slice with transaction_id still refuses",
			args:           map[string]any{"operation": "batch", "options": map[string]any{"transaction_id": "tx-empty"}, "changes": []any{}},
			wantSubstrings: []string{"empty", "dropped in transit", `edit(operation:"file")`},
		},
		{
			name:           "single null item",
			args:           map[string]any{"operation": "batch", "changes": []any{nil}},
			wantSubstrings: []string{"null", "dropped in transit", "tool-call serializer", `edit(operation:"file")`, "edit_file", "write_file"},
		},
		{
			name:           "all null items",
			args:           map[string]any{"operation": "batch", "changes": []any{nil, nil, nil}},
			wantSubstrings: []string{"all 3", "null", "dropped in transit", "tool-call serializer", `edit(operation:"file")`, "edit_file", "write_file"},
		},
		{
			name:           "all null items dry_run",
			args:           map[string]any{"operation": "batch", "dry_run": true, "changes": []any{nil, nil}},
			wantSubstrings: []string{"all 2", "null", "dropped in transit", `edit(operation:"file")`},
		},
		{
			name:           "mixed leading null and valid item",
			args:           map[string]any{"operation": "batch", "changes": []any{nil, validItem}},
			wantSubstrings: []string{"edits[0]", "null", "dropped in transit", "tool-call serializer", `edit(operation:"file")`},
			wantItemIndex:  func() *float64 { v := float64(0); return &v }(),
		},
		{
			name:           "mixed valid item and trailing null",
			args:           map[string]any{"operation": "batch", "changes": []any{validItem, nil}},
			wantSubstrings: []string{"edits[1]", "null", "dropped in transit", "tool-call serializer", `edit(operation:"file")`},
			wantItemIndex:  func() *float64 { v := float64(1); return &v }(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := mcpgo.CallToolRequest{}
			req.Params.Arguments = tc.args
			result, err := srv.handleFacade(context.Background(), "edit", req)
			require.NoError(t, err)
			require.True(t, result.IsError)

			payload := unmarshalBatchEditError(t, result)
			require.Equal(t, "invalid_argument", payload["error_code"])
			msg, _ := payload["message"].(string)
			for _, want := range tc.wantSubstrings {
				require.Contains(t, msg, want)
			}
			if tc.wantItemIndex != nil {
				data := payload["data"].(map[string]any)
				require.Equal(t, *tc.wantItemIndex, data["item_index"])
			}

			// Zero files written on any refusal.
			content, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			require.Equal(t, "before\n", string(content))
		})
	}

	// Legacy batch_edit surface gets the exact same refusal for empty and all-null edits.
	for _, edits := range []any{[]any{}, []any{nil, nil}, "[ null , null ]", "null"} {
		req := mcpgo.CallToolRequest{}
		req.Params.Arguments = map[string]any{"edits": edits}
		result, err := srv.handleBatchEdit(context.Background(), req)
		require.NoError(t, err)
		require.True(t, result.IsError)
		payload := unmarshalBatchEditError(t, result)
		require.Equal(t, "invalid_argument", payload["error_code"])
		require.Contains(t, payload["message"], "dropped in transit")
		require.Contains(t, payload["message"], `edit(operation:"file")`)
	}

	// Non-null malformed items preserve their existing validation errors.
	emptyObjReq := mcpgo.CallToolRequest{}
	emptyObjReq.Params.Arguments = map[string]any{"operation": "batch", "changes": []any{map[string]any{}}}
	emptyObjRes, err := srv.handleFacade(context.Background(), "edit", emptyObjReq)
	require.NoError(t, err)
	require.True(t, emptyObjRes.IsError)
	emptyObjPayload := unmarshalBatchEditError(t, emptyObjRes)
	require.Contains(t, emptyObjPayload["message"], "does not match a supported batch edit shape")
	require.NotContains(t, emptyObjPayload["message"], "dropped in transit")
}
