package localizationauth

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBatchDispatchRequiresOriginalNonceAndArguments(t *testing.T) {
	root := t.TempDir()
	t.Setenv(hookSessionDirEnvVar, root)
	args := map[string]any{
		"commit_evidence": "v2", "view": map[string]any{"checkout_id": "here"},
		"changes": []any{map[string]any{"old_string": "private source fragment"}},
	}
	for _, tc := range []struct {
		name, tool string
		mutate     func(map[string]any)
	}{
		{"wrong tool", "batch_edit", nil},
		{"wrong checkout", "edit", func(args map[string]any) { args["view"] = map[string]any{"checkout_id": "other"} }},
		{"different changes", "edit", func(args map[string]any) { delete(args, "changes") }},
		{"different version", "edit", func(args map[string]any) { args["commit_evidence"] = "v1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := maps.Clone(args)
			token := BeginBatch(tc.name, "edit", args)
			if token == "" {
				t.Fatal("no reservation")
			}
			request[ArgumentKey] = token
			if tc.mutate != nil {
				tc.mutate(request)
			}
			if TakeBatch(tc.tool, request) != nil {
				t.Fatal("changed request claimed a dispatch")
			}
			request = maps.Clone(args)
			request[ArgumentKey] = token
			if TakeBatch("edit", request) != nil {
				t.Fatal("replay claimed the abandoned dispatch")
			}
		})
	}
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), "private source fragment") {
			t.Errorf("persisted edit source in %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBatchReceiptAbandonedCall(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	args := map[string]any{"commit_evidence": "v1", "edits": []any{"a"}}
	token := BeginBatch("abandoned", "batch_edit", args)
	if token == "" {
		t.Fatal("no reservation")
	}
	if _, got := ConsumeBatch("abandoned", "batch_edit", args); got != nil {
		t.Fatal("undispatched call had a receipt")
	}
	args[ArgumentKey] = token
	if TakeBatch("batch_edit", args) != nil {
		t.Fatal("abandoned call authorized a later dispatch")
	}
}

func TestBatchReceiptSingleNativeConsumer(t *testing.T) {
	t.Setenv(hookSessionDirEnvVar, t.TempDir())
	args := map[string]any{"commit_evidence": "v1", "edits": []any{"a"}}
	token := BeginBatch("original", "batch_edit", args)
	request := maps.Clone(args)
	request[ArgumentKey] = token
	claim := TakeBatch("batch_edit", request)
	if claim == nil || request[ArgumentKey] != nil {
		t.Fatal("reservation not consumed cleanly")
	}
	proof := json.RawMessage(`{"transaction_id":"first"}`)
	if !claim.Publish(proof) || claim.Publish(proof) {
		t.Fatal("expected exactly one accepted result")
	}
	if _, got := ConsumeBatch("sibling", "batch_edit", args); got != nil {
		t.Fatal("sibling received original's proof")
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, got := ConsumeBatch("original", "batch_edit", args)
			if string(got) == string(proof) {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("got %d consumers, want one", winners.Load())
	}
}
