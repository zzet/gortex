package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
		require.Len(t, file.Replacements, 1)
		change := changes[file.Replacements[0].EditIndex].(map[string]any)
		require.Equal(t, testSHA256("package repo\n\n"+change["old_string"].(string)+"\n"), file.Pre)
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
	// No opt-in: ordinary responses omit the evidence envelope.
	awaitWorktreeBatch(t, f, f.primary, f.worktree, f.facade(t, f.primary, "edit", map[string]any{
		"operation": "batch", "options": map[string]any{"transaction_id": "written"},
		"view": map[string]any{"kind": "worktree", "path": f.worktree},
	}))
	ordinary := call("ordinary", []any{map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": "BatchChanged", "new_string": "Ordinary"}}, false, false)
	require.Contains(t, viewResultText(t, ordinary), "disk=committed")
	absent(ordinary)
}

func TestBatchEvidenceMissingReplacementsPreservesCommittedFiles(t *testing.T) {
	slot := &batchHandoffSlot{files: map[string]*batchHandoffFile{
		"b": {Replacements: []batchReplacement{{EditIndex: 1, Offset: 3, InsertedBytes: 2}}},
	}}
	receipt := batchTransactionReceipt{TransactionID: "committed-batch", DiskStatus: "committed", Files: []batchTransactionFile{
		{Path: "a", BeforeSHA256: testSHA256("old"), AfterSHA256: testSHA256("new")},
		{Path: "b", BeforeSHA256: testSHA256("old"), AfterSHA256: testSHA256("old++")},
	}}
	captureBatchHandoff(slot, receipt, map[string]*batchFileBuffer{"a": {}, "b": {}})
	result := slot.attach(mcplib.NewToolResultText("disk=committed"))
	h := result.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	require.Equal(t, "committed", h.DiskStatus)
	require.Len(t, h.Files, 2)
	require.Equal(t, batchHandoffFile{Path: "a", Pre: testSHA256("old"), Post: testSHA256("new"), Reason: "missing_replacements"}, h.Files[0])
	require.Equal(t, []batchReplacement{{EditIndex: 1, Offset: 3, InsertedBytes: 2}}, h.Files[1].Replacements)
}

func TestBatchEvidenceUnsetNoAllocations(t *testing.T) {
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"edits": []batchEditItem{atomicFileEdit("f", "old", "new")}}
	ctx := context.Background()
	result := mcplib.NewToolResultText("committed")
	receipt := batchTransactionReceipt{Files: []batchTransactionFile{{Path: "f", BeforeSHA256: "old", AfterSHA256: "new"}}}
	allocs := testing.AllocsPerRun(1000, func() {
		call, slot := requestBatchHandoff(ctx, req)
		capture, _ := call.Value(batchHandoffKey{}).(*batchHandoffSlot)
		captureBatchHandoff(capture, receipt, nil)
		if slot != nil || slot.attach(result) != result {
			t.Fatal("an ordinary batch opted into evidence")
		}
	})
	require.Zero(t, allocs, "evidence overhead on an ordinary batch")
}

func TestBatchEvidenceCRLFExecutionOrder(t *testing.T) {
	srv, dir := setupTestServer(t)
	file := writeCRLFGoFixture(t, srv, dir)
	before := readAtomicBatchFixture(t, file)
	// The symbol edit runs first. All three occurrences then expand by two bytes;
	// the last item replaces a fragment created by the symbol edit.
	edits := []batchEditItem{
		{Op: "edit_file", Path: file, OldString: "_ = ", NewString: "_   = ", ReplaceAll: true},
		{Op: "edit_symbol", SymbolID: "crlf.go::CrlfTarget", OldSource: "a := 1\r\n", NewSource: "a := 123\r\n"},
		atomicFileEdit(file, "123", "9"),
	}
	res := callBatchEdit(t, srv, map[string]any{"edits": edits, "commit_evidence": "v1"})
	require.False(t, res.IsError, "%v", res.Content)
	h := res.Meta.AdditionalFields["gortex/commit_evidence"].(*batchHandoff)
	require.Len(t, h.Files, 1)
	e := h.Files[0]
	require.Empty(t, e.Reason)
	require.Equal(t, []int{1, 0, 0, 0, 2}, replacementIndices(e.Replacements))
	after := readAtomicBatchFixture(t, file)
	require.Equal(t, testSHA256(after), e.Post)
	require.Equal(t, testSHA256(before), e.Pre)
	for i := len(e.Replacements) - 1; i >= 0; i-- {
		r := e.Replacements[i]
		item := edits[r.EditIndex]
		old, inserted := item.OldString, item.NewString
		if item.Op == "edit_symbol" {
			old, inserted = item.OldSource, item.NewSource
		}
		end := r.Offset + r.InsertedBytes
		require.Equal(t, inserted, after[r.Offset:end])
		after = after[:r.Offset] + old + after[end:]
	}
	require.Equal(t, before, after)
	wire, err := json.Marshal(h)
	require.NoError(t, err)
	require.NotContains(t, string(wire), "CrlfTarget")
	require.NotContains(t, string(wire), "a :=")
}

func replacementIndices(changes []batchReplacement) []int {
	indices := make([]int, len(changes))
	for i, change := range changes {
		indices[i] = change.EditIndex
	}
	return indices
}

func TestBatchEvidenceExactLimitAndUTF8Insertions(t *testing.T) {
	srv := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir := t.TempDir()
	file := writeAtomicBatchFixture(t, dir, "unicode.txt", strings.Repeat("π", batchReplacementLimit-1))
	res := callBatchEdit(t, srv, map[string]any{"commit_evidence": "v1", "compact": true, "edits": []any{
		map[string]any{"op": "edit_file", "path": file, "old_string": "", "new_string": "!", "replace_all": true},
	}})
	require.Contains(t, viewResultText(t, res), "disk=committed")
	h := res.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	require.Len(t, h.Files, 1)
	require.Empty(t, h.Files[0].Reason)
	require.Len(t, h.Files[0].Replacements, batchReplacementLimit)
	after := readAtomicBatchFixture(t, file)
	for i, r := range h.Files[0].Replacements {
		require.Equal(t, i*len("!π"), r.Offset)
		require.Equal(t, "!", after[r.Offset:r.Offset+r.InsertedBytes])
	}
}

func TestBatchEvidenceExplicitOmissions(t *testing.T) {
	srv := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir := t.TempDir()
	mixed := writeAtomicBatchFixture(t, dir, "a.txt", "abc\r\ndef\r\n")
	moved := writeAtomicBatchFixture(t, dir, "b.txt", "move")
	dest := filepath.Join(dir, "c.txt")
	deleted := writeAtomicBatchFixture(t, dir, "d.txt", "delete")
	many := writeAtomicBatchFixture(t, dir, "e.txt", strings.Repeat("a", batchReplacementLimit+1))
	res := callBatchEdit(t, srv, map[string]any{"commit_evidence": "v1", "compact": true, "edits": []batchEditItem{
		atomicFileEdit(mixed, "abc", "xyz"), atomicFileEdit(mixed, "xyz\ndef", "one\ntwo"),
		atomicFileMove(moved, dest, ""), atomicFileDelete(deleted, ""),
		{Op: "edit_file", Path: many, OldString: "a", NewString: "bb", ReplaceAll: true},
	}})
	require.Contains(t, viewResultText(t, res), "disk=committed")
	h := res.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	got := make(map[string]string)
	for _, file := range h.Files {
		got[file.Path] = file.Reason
		require.Empty(t, file.Replacements, "no partial reconstruction for %s", file.Path)
	}
	require.Equal(t, map[string]string{mixed: "eol_normalized", moved: "whole_file", dest: "whole_file", deleted: "whole_file", many: "replacement_limit"}, got)
	require.Equal(t, "one\r\ntwo\r\n", readAtomicBatchFixture(t, mixed))
	require.Equal(t, strings.Repeat("bb", batchReplacementLimit+1), readAtomicBatchFixture(t, many))
}
