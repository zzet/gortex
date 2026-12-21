package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newAtomicBatchTestServer(t *testing.T, watcher watcherHistory) *Server {
	t.Helper()
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	s := &Server{
		watcher:             watcher,
		session:             newSessionState(),
		mutationReindexWait: 100 * time.Millisecond,
	}
	// A pending batch hands its graph tickets to a background settler that
	// writes the final journal. Join it before the journal directory is
	// removed; cleanups run in reverse order, so this runs first.
	t.Cleanup(s.DrainBackground)
	return s
}

func writeAtomicBatchFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readAtomicBatchFixture(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func atomicFileEdit(path, oldText, newText string) batchEditItem {
	return batchEditItem{Op: "edit_file", Path: path, OldString: oldText, NewString: newText}
}

func prepareAtomicRecoveryFixture(t *testing.T, s *Server, id string, paths []string, before, after []string) batchTransactionReceipt {
	t.Helper()
	buffers := make(map[string]*batchFileBuffer, len(paths))
	results := make([]batchEditResult, len(paths))
	edits := make([]batchEditItem, len(paths))
	for i, path := range paths {
		edits[i] = atomicFileEdit(path, before[i], after[i])
		buffers[path] = &batchFileBuffer{
			absPath: path, relPath: filepath.Base(path), mode: 0o644,
			original: []byte(before[i]), content: []byte(after[i]),
			existsBefore: true, existsAfter: true, existenceSet: true,
		}
		results[i] = batchEditResult{Op: "edit_file", FilePath: filepath.Base(path), Status: "validated"}
	}
	receipt := batchTransactionReceipt{
		Version: batchTransactionVersion, TransactionID: id, Fingerprint: batchEditFingerprint(edits),
		Status: "preparing", DiskStatus: "unchanged", GraphStatus: "not_started",
		Results: results, Summary: batchSummary(results), StartedAt: time.Now().UTC(),
	}
	if err := s.prepareBatchJournal(&receipt, buffers, paths); err != nil {
		t.Fatal(err)
	}
	return receipt
}
