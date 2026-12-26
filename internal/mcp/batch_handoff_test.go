//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/localizationauth"
	"github.com/zzet/gortex/internal/platform"
)

func TestBatchEvidenceVersionNegotiation(t *testing.T) {
	s, _ := setupTestServer(t)
	spec, ok := s.facades.operation("edit", "batch")
	require.True(t, ok)
	exact := facadeSchemaMapForTest(t, s.facadeCapability(spec, "schema")["input_schema"])
	legacy, ok := s.facades.legacy("batch_edit")
	require.True(t, ok)
	for _, schema := range []map[string]any{
		facadeSchemaMapForTest(t, facadeToolDefinition("edit").InputSchema),
		facadeSchemaMapForTest(t, legacy.tool.InputSchema),
		exact,
	} {
		property := schema["properties"].(map[string]any)["commit_evidence"].(map[string]any)
		require.Equal(t, []any{"v1", "v2"}, property["enum"])
	}
	for _, invalid := range []any{"v3", "", nil, true, []any{"v2"}} {
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"commit_evidence": invalid}
		result, err := s.handleAtomicBatchEdit(context.Background(), req)
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Contains(t, viewResultText(t, result), "unsupported commit_evidence")
	}
}

func TestBatchHandoffOnlyForOriginalWorktreeCommit(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) { testOriginalWorktreeCommit(t, version) })
	}
}

func testOriginalWorktreeCommit(t *testing.T, version string) {
	t.Setenv("GORTEX_HOOK_SESSION_DIR", t.TempDir())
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
			args["commit_evidence"] = version
			args[localizationauth.ArgumentKey] = localizationauth.BeginBatch("call", "edit", args)
		}
		echo := maps.Clone(args)
		result, err := f.srv.mcpServer.GetTool("edit").Handler(WithSessionCWD(context.Background(), f.primary), req)
		require.NoError(t, err)
		_, proof := localizationauth.ConsumeBatch("call", "edit", echo)
		if result.Meta == nil || result.Meta.AdditionalFields[batchHandoffMeta] == nil {
			require.Nil(t, proof, "preview, rejection, status and replay must leave no receipt")
		} else {
			want, err := json.Marshal(result.Meta.AdditionalFields[batchHandoffMeta])
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(proof))
			require.NotContains(t, viewResultText(t, result), echo[localizationauth.ArgumentKey])
		}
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
	require.Equal(t, version, h.Version)
	if version == "v2" {
		require.NotEmpty(t, h.GraphStatus)
		require.Contains(t, viewResultText(t, result), " graph="+h.GraphStatus+"\n")
	} else {
		wire, err := json.Marshal(h)
		require.NoError(t, err)
		require.NotContains(t, string(wire), "graph_status")
		require.NotContains(t, string(wire), `"eol":`)
		require.NotContains(t, string(wire), "crlf_mask")
	}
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
	manifest, err := platform.ReadFile(batchManifestPath("written"))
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

// Model a ready result winning the select after its deadline. Ordering two
// already-ready channels in a real select would make this check probabilistic.
func TestBatchHookReceiptReadyAfterDeadline(t *testing.T) {
	t.Setenv("GORTEX_HOOK_SESSION_DIR", t.TempDir())
	for _, tool := range []string{"edit", "batch_edit"} {
		t.Run(tool, func(t *testing.T) {
			args := map[string]any{"commit_evidence": "v2", "edits": []batchEditItem{atomicFileEdit("f", "old", "new")}}
			args[localizationauth.ArgumentKey] = localizationauth.BeginBatch("call", tool, args)
			claim := localizationauth.TakeBatch(tool, args)
			require.NotNil(t, claim)
			window := &batchReplyWindow{}
			parent := context.WithValue(t.Context(), batchReceiptKey{}, window)
			child, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
			defer cancel()
			slot := batchHandoffSlot{data: &batchHandoff{
				Version: "v2", Transaction: "late", DiskStatus: "committed", Files: []batchHandoffFile{{Path: "f"}},
			}}
			result := slot.attach(mcplib.NewToolResultText("successful commit"))
			require.False(t, finishedToolResultExpired(parent, child, tool), "receipt must not turn a ready reply into an error")
			window.publishBatchReceipt(parent, claim, result)
			_, proof := localizationauth.ConsumeBatch("call", tool, args)
			require.Nil(t, proof, "a result past the child deadline must not arm a receipt")
		})
	}
}

func TestBatchHookReceiptDeadline(t *testing.T) {
	t.Setenv("GORTEX_HOOK_SESSION_DIR", t.TempDir())
	srv := newAtomicBatchTestServer(t, mutationTestWatcher{})
	srv.ToolCallTimeout = time.Second
	synctest.Test(t, func(t *testing.T) {
		args := map[string]any{"commit_evidence": "v2", "edits": []batchEditItem{atomicFileEdit("f", "old", "new")}}
		args[localizationauth.ArgumentKey] = localizationauth.BeginBatch("call", "batch_edit", args)
		require.NotEmpty(t, args[localizationauth.ArgumentKey])
		req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "batch_edit", Arguments: args}}
		finish := make(chan struct{})
		handler := srv.boundToolHandler(func(child context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			<-finish // force the timeout arm to win before the late commit
			slot := batchHandoffSlot{data: &batchHandoff{
				Version: "v2", Transaction: "late", DiskStatus: "committed", Files: []batchHandoffFile{{Path: "f"}},
			}}
			return slot.attach(mcplib.NewToolResultText("late successful commit")), nil
		})
		result, err := handler(t.Context(), req)
		close(finish)
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Contains(t, viewResultText(t, result), "deadline")
		synctest.Wait()
		_, proof := localizationauth.ConsumeBatch("call", "batch_edit", args)
		require.Nil(t, proof)
	})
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

func TestBatchEvidenceV2NormalizedReplaceAll(t *testing.T) {
	srv := newAtomicBatchTestServer(t, mutationTestWatcher{})
	before := "π|red\r\nblue\r\ngreen|red\r\nblue\ngreen|red\nblue\r\ngreen|終"
	file := writeAtomicBatchFixture(t, t.TempDir(), "colors.txt", before)
	edits := []batchEditItem{
		{Op: "edit_file", Path: file, OldString: "red\nblue\ngreen", NewString: "α\nβ\nγ\nδ", ReplaceAll: true},
		atomicFileEdit(file, "δ|終", "done"),
	}
	res := callBatchEdit(t, srv, map[string]any{"commit_evidence": "v2", "compact": true, "edits": edits})
	require.False(t, res.IsError, "%v", res.Content)
	require.NotNil(t, res.Meta)
	h := res.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	require.Equal(t, "v2", h.Version)
	require.NotEmpty(t, h.GraphStatus)
	require.Contains(t, viewResultText(t, res), " graph="+h.GraphStatus+"\n")
	require.Len(t, h.Files, 1)
	e := h.Files[0]
	require.Empty(t, e.Reason)
	after := readAtomicBatchFixture(t, file)
	require.Equal(t, "π|α\r\nβ\r\nγ\r\nδ|α\nβ\nγ\nδ|α\nβ\nγ\ndone", after)
	require.Equal(t, testSHA256(before), e.Pre)
	require.Equal(t, testSHA256(after), e.Post)
	// The two mixed spans tie, so their insertions are shorter than the first.
	wire, err := json.Marshal(e.Replacements)
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"edit_index":0,"offset":3,"inserted_bytes":14,"eol":"crlf"},
		{"edit_index":0,"offset":18,"inserted_bytes":11,"eol":"mixed","crlf_mask":"AQ=="},
		{"edit_index":0,"offset":30,"inserted_bytes":11,"eol":"mixed","crlf_mask":"Ag=="},
		{"edit_index":1,"offset":39,"inserted_bytes":4}
	]`, string(wire))
	meta, err := json.Marshal(res.Meta)
	require.NoError(t, err)
	require.NotContains(t, string(meta), "blue")
	require.NotContains(t, string(meta), "α")
	t.Logf("compact _meta (%d bytes): %s", len(meta), meta)
}

func TestBatchEvidenceV2LineEndings(t *testing.T) {
	for _, tc := range []struct {
		name, before, old, replacement, after, eol, mask string
	}{
		{"crlf-on-lf", "a\nb", "a\r\nb", "x\r\ny\r\nz", "x\ny\nz", "lf", ""},
		{"lone-cr", "a\r\r\nb\nc", "a\r\r\nb\r\nc", "x\r\r\ny\rz\r\nw", "x\r\ny\rz\nw", "mixed", "AQ=="},
		{"mixed-crlf-majority", "a\r\nb\r\nc\r\nd\r\ne\r\nf\r\ng\r\nh\r\ni\nj\r\nk", "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk", "x\ny", "x\r\ny", "mixed", "/wI="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAtomicBatchTestServer(t, mutationTestWatcher{})
			file := writeAtomicBatchFixture(t, t.TempDir(), "source.txt", tc.before)
			res := callBatchEdit(t, srv, map[string]any{"commit_evidence": "v2", "edits": []batchEditItem{
				atomicFileEdit(file, tc.old, tc.replacement),
			}})
			require.False(t, res.IsError, "%v", res.Content)
			h := res.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
			require.Equal(t, unmarshalResult(t, res)["graph_status"], h.GraphStatus)
			require.Equal(t, tc.after, readAtomicBatchFixture(t, file))
			require.Len(t, h.Files, 1)
			require.Len(t, h.Files[0].Replacements, 1)
			r := h.Files[0].Replacements[0]
			require.Equal(t, len(tc.after), r.InsertedBytes)
			require.Equal(t, tc.eol, r.EOL)
			require.Equal(t, tc.mask, base64.StdEncoding.EncodeToString(r.CRLFMask))
		})
	}
}

func TestBatchEvidenceV2SymbolRegion(t *testing.T) {
	srv, dir := setupTestServer(t)
	file := writeCRLFGoFixture(t, srv, dir)
	before := readAtomicBatchFixture(t, file)
	edits := []batchEditItem{
		atomicFileEdit(file, "123", "9"),
		{Op: "edit_symbol", SymbolID: "crlf.go::CrlfTarget", OldSource: "a := 1\n\tb := 2", NewSource: "a := 123\n\tb := 456"},
	}
	res := callBatchEdit(t, srv, map[string]any{"commit_evidence": "v2", "edits": edits})
	require.False(t, res.IsError, "%v", res.Content)
	h := res.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	require.Len(t, h.Files, 1)
	offset := strings.Index(before, "a := 1")
	require.Equal(t, []batchReplacement{
		{EditIndex: 1, Offset: offset, InsertedBytes: len("a := 123\r\n\tb := 456"), EOL: "crlf"},
		{EditIndex: 0, Offset: offset + len("a := "), InsertedBytes: 1},
	}, h.Files[0].Replacements)
	require.Equal(t, strings.Replace(before, "a := 1\r\n\tb := 2", "a := 9\r\n\tb := 456", 1), readAtomicBatchFixture(t, file))
}

func TestBatchEvidenceV2MaskBudgetAcrossFiles(t *testing.T) {
	srv := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir := t.TempDir()
	const limit = 64 << 10
	large := strings.Repeat("\n", (limit-1)*8)
	a := writeAtomicBatchFixture(t, dir, "a.txt", "x\r"+large)
	b := writeAtomicBatchFixture(t, dir, "b.txt", "x\r\ny\nz")
	c := writeAtomicBatchFixture(t, dir, "c.txt", "prefix:x\r\ny\nz")
	res := callBatchEdit(t, srv, map[string]any{"commit_evidence": "v2", "edits": []batchEditItem{
		atomicFileEdit(a, "x"+large, "one"),
		atomicFileEdit(b, "x\ny\nz", "two"),
		atomicFileEdit(c, "prefix:", "done:"),
		atomicFileEdit(c, "x\ny\nz", "three"),
	}})
	require.False(t, res.IsError, "%v", res.Content)
	h := res.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	files := make(map[string]batchHandoffFile)
	for _, file := range h.Files {
		files[file.Path] = file
	}
	require.Len(t, files[a].Replacements[0].CRLFMask, limit-1)
	require.Equal(t, []byte{1}, files[b].Replacements[0].CRLFMask)
	require.Equal(t, batchHandoffFile{Path: c, Pre: testSHA256("prefix:x\r\ny\nz"), Post: testSHA256("done:three"), Reason: "eol_normalized"}, files[c])
	require.Equal(t, "done:three", readAtomicBatchFixture(t, c))
}

func TestBatchEvidenceV2RefusesLossyInverse(t *testing.T) {
	// A CRCRLF in the request leaves a literal CR after one normalization.
	// Even a reported match must not authorize a different removed span.
	slot := &batchHandoffSlot{version: "v2", files: make(map[string]*batchHandoffFile)}
	plan := &plannedBatchEdit{absPath: "a"}
	slot.record(plan, findEOLMatches("x", "x"), 0, "x", "x", "z")
	matches := eolMatches{normalized: true, spans: []eolSpan{{0, 4}}}
	slot.record(plan, matches, 0, "a\r\nb", "a\r\r\nb", "new")
	require.Equal(t, &batchHandoffFile{Reason: "eol_normalized"}, slot.files["a"])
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
