package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func batchFixture(t *testing.T, before, after string) (HookInput, map[string]any, map[string]any) {
	t.Helper()
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "file.txt")
	if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	input := HookInput{
		SessionID: "parent/child", AgentID: "child", CWD: root, ToolUseID: "call1", ToolName: "mcp__gortex__edit",
		ToolInput: map[string]any{
			"operation": "batch", "commit_evidence": "v2",
			"changes": []any{map[string]any{"path": "file.txt", "old_string": before, "new_string": after}},
		},
	}
	file := map[string]any{
		"path": path, "before_sha256": batchDigest([]byte(before)), "after_sha256": batchDigest([]byte(after)),
		"replacements": []any{map[string]any{"edit_index": 0, "offset": 0, "inserted_bytes": len(after)}},
	}
	proof := map[string]any{"version": "v2", "transaction_id": "tx", "disk_status": "committed", "files": []any{file}}
	return input, proof, file
}

func recordFixture(t *testing.T, input HookInput, proof map[string]any) sessionState {
	t.Helper()
	encoded, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	recordBatchEvidence(input, encoded)
	return loadSessionState(input.SessionID)
}

func TestBatchEvidenceMixedReplaceAllAndSymbol(t *testing.T) {
	input, proof, f := batchFixture(t, "0a\r\nb\r\nc\n/a\nb\nc\r\n!", "0µ\r\n/µ\nend")
	input.ToolInput["changes"] = []any{
		map[string]any{"path": "file.txt", "old_string": "a\r\nb\nc\r\n", "new_string": "µ\r\n", "replace_all": true},
		map[string]any{"op": "edit_symbol", "id": "file.txt::X", "old_source": "!", "new_source": "end"},
	}
	f["replacements"] = []any{
		map[string]any{"edit_index": 0, "offset": 1, "inserted_bytes": 4, "eol": "mixed", "crlf_mask": "Aw=="},
		map[string]any{"edit_index": 0, "offset": 6, "inserted_bytes": 3, "eol": "mixed", "crlf_mask": "BA=="},
		map[string]any{"edit_index": 1, "offset": 9, "inserted_bytes": 3},
	}
	// Whole-file operations have no reversible fragments. They must neither
	// receive credit nor poison independent, verifiable files in this batch.
	proof["files"] = []any{map[string]any{"path": filepath.Join(input.CWD, "gone"), "reason": "whole_file"}, f}
	st := recordFixture(t, input, proof)
	want := []verifiedSplice{{1, 8, 4}, {6, 7, 3}, {9, 1, 3}}
	if len(st.WrittenPaths) != 1 || st.WrittenPaths[0] != f["path"] || len(st.VerifiedEdits) != 1 || !slices.Equal(st.VerifiedEdits[0].Edits, want) {
		t.Fatalf("expected byte-accurate forward splices: %+v", st)
	}
	if other := loadSessionState("parent_child"); len(other.VerifiedEdits) != 0 || len(other.WrittenPaths) != 0 {
		t.Fatal("sanitized session name collision leaked ownership")
	}
	input.AgentID = ""
	input.ToolUseID = "retry"
	st = recordFixture(t, input, proof)
	if main, sub := st.writersOf(st.WrittenPaths[0]); main || !sub || len(st.VerifiedEdits) != 1 {
		t.Fatalf("a redelivery changed the credited agent: %+v", st)
	}
}

func TestBatchEvidenceNormalizesOnce(t *testing.T) {
	for _, tc := range []struct{ eol, before, old, after, mask string }{
		{"lf", "a\nb\r", "a\r\nb\r", "new\r\n", ""},
		{"crlf", "a\r\nb\r", "a\nb\r", "new\r\r\n", ""},
		{"mixed", "a\r\nb\n", "a\nb\n", "new\r\n", "AQ=="}, // tie uses LF
	} {
		t.Run(tc.eol, func(t *testing.T) {
			input, proof, f := batchFixture(t, tc.before, tc.after)
			input.ToolInput["changes"] = []any{map[string]any{"path": "file.txt", "old_string": tc.old, "new_string": "new\r\r\n"}}
			r := f["replacements"].([]any)[0].(map[string]any)
			r["eol"] = tc.eol
			if tc.mask != "" {
				r["crlf_mask"] = tc.mask
			}
			st := recordFixture(t, input, proof)
			want := []verifiedSplice{{0, len(tc.before), len(tc.after)}}
			if len(st.VerifiedEdits) != 1 || !slices.Equal(st.VerifiedEdits[0].Edits, want) {
				t.Fatalf("bad reconstructed widths: %+v", st)
			}
		})
	}
}

func TestBatchEvidenceRejectsInvalidProof(t *testing.T) {
	for _, which := range []string{"version", "mask bits", "mask padding", "mask alphabet", "v1 mask", "offset", "overflow", "index", "length", "missing index", "before", "inserted", "target", "reason", "checkout", "root", "missing call", "limit"} {
		t.Run(which, func(t *testing.T) {
			input, proof, f := batchFixture(t, "a\r\nb\n", "new\n")
			edit := input.ToolInput["changes"].([]any)[0].(map[string]any)
			edit["old_string"] = "a\nb\n"
			r := f["replacements"].([]any)[0].(map[string]any)
			r["eol"], r["crlf_mask"] = "mixed", "AQ=="
			switch which {
			case "version":
				proof["version"], input.ToolInput["commit_evidence"] = "future", "future"
			case "mask bits":
				r["crlf_mask"] = "BQ=="
			case "mask padding":
				r["crlf_mask"] = "AR=="
			case "mask alphabet":
				r["crlf_mask"] = "AQ!!"
			case "v1 mask":
				proof["version"], input.ToolInput["commit_evidence"] = "v1", "v1"
			case "offset":
				r["offset"] = -1
			case "overflow":
				r["offset"] = int64(1<<63 - 1)
			case "index":
				r["edit_index"] = 1
			case "length":
				r["inserted_bytes"] = 3
			case "missing index":
				delete(r, "edit_index")
			case "before":
				f["before_sha256"] = strings.Repeat("a", 64)
			case "inserted":
				edit["new_string"] = "bad\n"
			case "target":
				edit["path"] = filepath.Join(input.CWD, "unrelated.txt")
			case "reason":
				f["reason"] = "missing_replacements"
			case "checkout":
				input.ToolInput["view"] = map[string]any{"kind": "worktree", "checkout_id": "requested"}
				proof["checkout_id"], proof["checkout_root"], proof["checkout_incarnation"] = "other", input.CWD, "incarnation"
			case "root":
				proof["checkout_id"], proof["checkout_root"], proof["checkout_incarnation"] = "id", t.TempDir(), "incarnation"
			case "missing call":
				input.ToolUseID = ""
			case "limit":
				f["replacements"] = slices.Repeat([]any{r}, 1025)
			}
			if st := recordFixture(t, input, proof); len(st.VerifiedEdits) != 0 || len(st.WrittenPaths) != 0 {
				t.Fatalf("invalid proof credited: %+v", st)
			}
		})
	}
}

func TestBatchEvidenceSelectedWorktree(t *testing.T) {
	input, proof, file := batchFixture(t, "before", "after")
	root := input.CWD
	input.CWD = t.TempDir()
	input.ToolInput["view"] = map[string]any{"kind": "worktree", "checkout_id": "selected"}
	proof["checkout_id"], proof["checkout_root"], proof["checkout_incarnation"] = "selected", root, "incarnation"
	st := recordFixture(t, input, proof)
	if len(st.WrittenPaths) != 1 || st.WrittenPaths[0] != file["path"] {
		t.Fatalf("expected the selected checkout, not the caller's checkout: %+v", st)
	}
}

func TestBatchEvidenceCanonicalParentsNotLeaf(t *testing.T) {
	for _, which := range []string{"parent", "leaf", "escape"} {
		t.Run(which, func(t *testing.T) {
			input, proof, f := batchFixture(t, "before", "after")
			root, real := input.CWD, f["path"].(string)
			link := filepath.Join(t.TempDir(), "alias")
			target := root
			switch which {
			case "parent":
				input.CWD = link
				input.ToolInput["view"] = map[string]any{"kind": "worktree", "path": root}
				proof["checkout_id"], proof["checkout_root"], proof["checkout_incarnation"] = "id", link, "current"
				f["path"] = filepath.Join(link, "file.txt")
			case "leaf":
				link, target = filepath.Join(root, "alias.txt"), real
				f["path"] = link
			case "escape":
				input.CWD = t.TempDir()
				link = filepath.Join(input.CWD, "escape")
				f["path"] = filepath.Join(link, "file.txt")
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			input.ToolInput["changes"].([]any)[0].(map[string]any)["path"] = f["path"]
			st := recordFixture(t, input, proof)
			if which == "parent" {
				changes := &changeSet{RepoRoot: link, ChangedFiles: []string{"file.txt"}}
				attr := attributeChanges(sessionScope{SessionID: input.SessionID, CWD: link}, changes)
				if len(st.VerifiedEdits) != 1 || st.VerifiedEdits[0].Path != f["path"] || !slices.Equal(attr.OwnedFiles, changes.ChangedFiles) {
					t.Fatalf("server spelling lost in symlinked checkout: edits=%+v attribution=%+v", st.VerifiedEdits, attr)
				}
			} else if len(st.WrittenPaths) != 0 {
				t.Fatalf("credited unsafe symlink: %+v", st)
			}
		})
	}
}

func TestBatchEvidenceRetainsOnlyContiguousHistory(t *testing.T) {
	input, proof, f := batchFixture(t, "a", "b")
	recordFixture(t, input, proof)
	advance := func(before, after string) sessionState {
		if err := os.WriteFile(f["path"].(string), []byte(after), 0o600); err != nil {
			t.Fatal(err)
		}
		proof["transaction_id"] = after
		f["before_sha256"], f["after_sha256"] = batchDigest([]byte(before)), batchDigest([]byte(after))
		input.ToolInput["changes"] = []any{map[string]any{"path": "file.txt", "old_string": before, "new_string": after}}
		return recordFixture(t, input, proof)
	}
	if st := advance("b", "c"); len(st.VerifiedEdits) != 2 || st.VerifiedEdits[0].AfterSHA256 != st.VerifiedEdits[1].BeforeSHA256 {
		t.Fatalf("lost connected hunk history: %+v", st.VerifiedEdits)
	}
	if st := advance("outside edit", "d"); len(st.VerifiedEdits) != 1 || st.VerifiedEdits[0].TransactionID != "d" {
		t.Fatalf("retained disconnected history: %+v", st.VerifiedEdits)
	}
}

func TestBatchEvidenceCreditsNewWritesAtCapacity(t *testing.T) {
	input, proof, f := batchFixture(t, "a", "b")
	var full sessionState
	for i := range sessionWrittenPathsCap {
		path := filepath.Join(input.CWD, strconv.Itoa(i))
		full.recordWrites([]string{path}, true)
		full.VerifiedEdits = append(full.VerifiedEdits, verifiedBatchFile{
			Path: path, TransactionID: strconv.Itoa(i), BeforeSHA256: batchDigest([]byte("x")), AfterSHA256: batchDigest([]byte("y")),
			Edits: []verifiedSplice{{0, 1, 1}},
		})
	}
	saveSessionState(input.SessionID, full)
	st := recordFixture(t, input, proof)
	path := f["path"].(string)
	if !st.WrittenPathsTruncated || !slices.Equal(st.WrittenPaths, full.WrittenPaths) {
		t.Fatal("a new proof displaced an earlier write at the path cap")
	}
	if main, sub := st.writersOf(full.WrittenPaths[0]); main || !sub {
		t.Fatal("lost the original subagent credit")
	}
	if len(st.VerifiedEdits) > sessionWrittenPathsCap || len(st.VerifiedEdits) == 0 || st.VerifiedEdits[len(st.VerifiedEdits)-1].Path != path {
		t.Fatal("expected the newest proof to survive history compaction")
	}
}

func TestBatchEvidenceLegacyDeletion(t *testing.T) {
	input, proof, _ := batchFixture(t, "removed", "")
	input.ToolName = "mcp__gortex__batch_edit"
	input.ToolInput = map[string]any{"commit_evidence": "v1", "edits": `[{"path":"file.txt","old_string":"removed","new_string":""}]`}
	proof["version"] = "v1"
	st := recordFixture(t, input, proof)
	if len(st.VerifiedEdits) != 1 || !slices.Equal(st.VerifiedEdits[0].Edits, []verifiedSplice{{0, 7, 0}}) {
		t.Fatalf("deletion into an empty regular file not credited: %+v", st)
	}
}
