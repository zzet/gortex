package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestBatchEvidenceVersionNegotiation(t *testing.T) {
	s, _ := setupTestServer(t)
	spec, ok := s.facades.operation("edit", "batch")
	require.True(t, ok)
	exact := facadeSchemaMapForTest(t, s.facadeCapability(spec, true)["input_schema"])
	for _, schema := range []map[string]any{
		facadeSchemaMapForTest(t, facadeToolDefinition("edit").InputSchema),
		exact,
	} {
		property := schema["properties"].(map[string]any)["commit_evidence"].(map[string]any)
		require.Equal(t, []any{"v1"}, property["enum"])
	}
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"commit_evidence": "v2"}
	result, err := s.handleAtomicBatchEdit(context.Background(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, viewResultText(t, result), "unsupported commit_evidence")
}

func TestBatchHandoffOnlyForOriginalWorktreeCommit(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	changes := worktreeBatchChanges("New")
	call := func(id string, items []any, optIn, dry bool) *mcplib.CallToolResult {
		t.Helper()
		args := worktreeBatchArgs(items, id)
		if items == nil {
			delete(args, "changes")
		}
		args["dry_run"] = dry
		args["output"] = map[string]any{"compact": true}
		args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
		req := mcplib.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "edit", args
		if optIn {
			args["commit_evidence"] = "v1"
		}
		result, err := f.srv.mcpServer.GetTool("edit").Handler(WithSessionCWD(context.Background(), f.primary), req)
		require.NoError(t, err)
		return result
	}
	absent := func(r *mcplib.CallToolResult) {
		t.Helper()
		if r.Meta != nil {
			require.NotContains(t, r.Meta.AdditionalFields, batchHandoffMeta)
		}
	}
	absent(call("preview", changes, true, true))
	absent(call("bad-guard", worktreeBatchChanges("Missing"), true, false))
	result := call("written", changes, true, false)
	require.False(t, result.IsError, viewResultText(t, result))
	require.NotNil(t, result.Meta)
	h, ok := result.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	require.True(t, ok)
	require.Equal(t, "v1", h.Version)
	require.Equal(t, f.checkoutID, h.CheckoutID)
	require.Equal(t, f.worktree, h.Root)
	require.Equal(t, "committed", h.DiskStatus)
	require.Equal(t, "written", h.Transaction)
	require.Len(t, h.Files, 2)
	for _, file := range h.Files {
		require.Equal(t, f.worktree, filepath.Dir(file.Path))
		require.NotNil(t, file.Before)
		require.Contains(t, *file.Before, "New()")
		require.Equal(t, digestBatchBytes([]byte(*file.Before)), file.Pre)
		after, err := os.ReadFile(file.Path)
		require.NoError(t, err)
		require.Equal(t, digestBatchBytes(after), file.Post)
	}
	manifest, err := os.ReadFile(batchManifestPath("written"))
	require.NoError(t, err)
	require.NotContains(t, string(manifest), "package repo")
	require.NotContains(t, viewResultText(t, result), "package repo")
	absent(call("written", nil, true, false))
	absent(call("written", changes, true, false))
	// No opt-in: the regular receipt alone must not disclose a preimage.
	awaitWorktreeBatch(t, f, f.primary, f.worktree, f.facade(t, f.primary, "edit", map[string]any{
		"operation": "batch", "options": map[string]any{"transaction_id": "written"},
		"view": map[string]any{"kind": "worktree", "path": f.worktree},
	}))
	ordinary := call("ordinary", []any{map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": "BatchChanged", "new_string": "Ordinary"}}, false, false)
	require.Contains(t, viewResultText(t, ordinary), "disk=committed")
	absent(ordinary)
}

func TestBatchHandoffLifecycleAndLimits(t *testing.T) {
	ctx, slot := requestBatchHandoff(context.Background(), mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: map[string]any{"commit_evidence": "v1"}}})
	r := batchTransactionReceipt{DiskStatus: "committed", Files: []batchTransactionFile{
		{Path: "created", BeforeAbsent: true, AfterSHA256: digestBatchBytes(nil)},
		{Path: "deleted", BeforeSHA256: digestBatchBytes(nil), AfterAbsent: true},
		{Path: "binary", BeforeSHA256: digestBatchBytes([]byte{0})},
		{Path: "large", AfterSHA256: "large"},
	}}
	captureBatchHandoff(ctx, r, map[string]*batchFileBuffer{"created": {}, "deleted": {}, "binary": {original: []byte{0}}, "large": {content: make([]byte, batchHandoffImageLimit+1)}})
	h := slot.attach(mcplib.NewToolResultText("ok")).Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	require.Equal(t, 2, h.Omitted)
	require.Len(t, h.Files, 2)
	require.Nil(t, h.Files[0].Before)
	require.Equal(t, "", h.Files[0].Pre)
	require.Equal(t, digestBatchBytes(nil), h.Files[0].Post)
	require.NotNil(t, h.Files[1].Before)
	require.Equal(t, "", *h.Files[1].Before)
	require.Equal(t, "", h.Files[1].Post)
}
