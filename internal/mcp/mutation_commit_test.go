package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// resultJSON parses a successful tool payload.
func resultJSON(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	require.NotNil(t, res)
	require.False(t, res.IsError, "expected success, got: %s", resultText(res))
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(resultText(res)), &payload))
	return payload
}

// newMutationServer builds the smallest Server the single-file mutating tools
// need: session bookkeeping, no indexer. Without an indexer the graph half of
// every receipt reports "stale", which is exactly the separation under test.
func newMutationServer() *Server {
	return &Server{session: &sessionState{}}
}

func writeFileRequest(args map[string]any) mcp.CallToolRequest {
	req := mcp.CallToolRequest{}
	req.Params.Name = "write_file"
	req.Params.Arguments = args
	return req
}

func editFileRequest(args map[string]any) mcp.CallToolRequest {
	req := mcp.CallToolRequest{}
	req.Params.Name = "edit_file"
	req.Params.Arguments = args
	return req
}

// commitHeldFileMutationForTest supplies the real path lock now required by
// the primitive. Keep the original request context (including cancellation and
// checkout refusal evidence) so these existing deeper-boundary tests still
// exercise their intended guard rather than a lock-admission refusal.
func (s *Server) commitHeldFileMutationForTest(t *testing.T, ctx context.Context,
	tool, mutationID, fingerprint, relPath, absPath string, data []byte, perm os.FileMode,
) (*mutationCommitRecord, error) {
	t.Helper()
	held, release, err := acquireMutationPath(context.Background(), absPath)
	require.NoError(t, err)
	defer release()
	ctx = context.WithValue(ctx, mutationPathAdmissionKey{}, held.Value(mutationPathAdmissionKey{}))
	return s.commitFileMutation(ctx, tool, mutationID, fingerprint, relPath, absPath, data, perm)
}

// --- Criterion: timeout BEFORE the write applies nothing -------------------

// A cancelled request must not reach the disk. The handler takes its
// cancellation gate between registering the commit and calling AtomicWriteFile,
// so the refusal is a guarantee rather than a race the caller has to reason
// about.
func TestWriteFileCancelledBeforeCommitAppliesNothing(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "never_written.go")

	s := newMutationServer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := s.handleWriteFile(ctx, writeFileRequest(map[string]any{
		"path": target, "content": "package p\n",
	}))
	require.NoError(t, err)
	require.True(t, res.IsError)

	_, statErr := os.Stat(target)
	require.True(t, os.IsNotExist(statErr), "a cancelled write must not create the file")
}

// The gate that matters sits AFTER the mutation lock, not only in front of it.
// A deadline that lands while the handler is reading, matching, or parse-gating
// leaves it holding the lock with a dead context — exactly the state
// boundHandler leaves a detached handler in — and it must still refuse rather
// than commit. mutationPreCommitHook is the only way into that window.
func TestEditFileCancelledInsideCommitWindowWritesNothing(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "guarded.txt")
	require.NoError(t, os.WriteFile(target, []byte("alpha\n"), 0o644))

	s := newMutationServer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reached bool
	s.mutationPreCommitHook = func(record *mutationCommitRecord) {
		reached = true
		// The record exists before the gate, so a client can always ask what
		// happened even for a mutation that never starts.
		require.Equal(t, mutationDiskInFlight, record.diskStatus())
		cancel()
	}

	res, err := s.handleEditFile(ctx, editFileRequest(map[string]any{
		"path": target, "old_string": "alpha", "new_string": "beta",
	}))
	require.NoError(t, err)
	require.True(t, reached, "the handler must reach the commit window")
	require.True(t, res.IsError)
	require.Contains(t, resultText(res), "disk_status=not_applied")
	require.Contains(t, resultText(res), "Retrying is safe")

	content, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, "alpha\n", string(content), "the file must be untouched")

	record, ok := s.mutationCommits.recentForPath(target)
	require.True(t, ok, "the refusal must still be recorded")
	require.Equal(t, mutationDiskNotApplied, record.diskStatus())
}

// The same window for write_file, where the target does not exist yet: a
// cancelled create must leave no file behind at all.
func TestWriteFileCancelledInsideCommitWindowCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "not_created.go")

	s := newMutationServer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.mutationPreCommitHook = func(*mutationCommitRecord) { cancel() }

	res, err := s.handleWriteFile(ctx, writeFileRequest(map[string]any{
		"path": target, "content": "package p\n",
	}))
	require.NoError(t, err)
	require.True(t, res.IsError)

	_, statErr := os.Stat(target)
	require.True(t, os.IsNotExist(statErr), "a cancelled create must not leave a file")
}

// --- Criterion: timeout AFTER the write reports the commit -----------------

// The regression from the issue. boundHandler answers at the deadline while the
// handler keeps running; once that handler has committed, the answer must say
// so instead of "treat any side effect as unknown".
func TestAbandonedCallReportsCommittedDiskWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "landed.go")

	s := newMutationServer()
	// The deadline must fire after the commit, and it starts before the
	// handler runs, so the budget has to cover the atomic write. A 150ms
	// budget lost that race on a slow Windows runner and the answer correctly
	// said the write was still in flight. Two seconds is a wide margin over one
	// small write.
	s.ToolCallTimeout = 2 * time.Second

	committed := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	defer func() { close(release); <-finished }()
	handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		defer close(finished)
		record, err := s.commitHeldFileMutationForTest(t, ctx, "write_file", "", "fp", "landed.go", target,
			[]byte("package p\n"), 0o644)
		require.NoError(t, err)
		require.Equal(t, mutationDiskCommitted, record.diskStatus())
		close(committed)
		// Stand in for the post-commit graph refresh that outran the budget:
		// mutationReindexState can fall through to a synchronous, contextless
		// IncrementalReindexRepo, which is where the reporter's 59s went.
		// Holding until the test has its answer keeps the handler running
		// past the deadline however fast or slow the runner is.
		finishWait := indexer.BeginPublicationWait(ctx, "commit-race-fixture", "graph_refresh")
		defer finishWait()
		<-release
		return mcp.NewToolResultText("applied"), nil
	}

	req := mcp.CallToolRequest{}
	req.Params.Name = "write_file"
	res, err := s.boundToolHandler(handler)(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsError)

	<-committed
	text := resultText(res)
	require.Contains(t, text, "WAS COMMITTED")
	require.Contains(t, text, "Do NOT retry")
	require.NotContains(t, text, "treat any side effect as unknown")

	// The structured tail is what a client parses.
	_, encoded, found := strings.Cut(text, "mutation_commit=")
	require.True(t, found, "abandoned response must carry a machine-readable receipt")
	var verdict mutationCommitVerdict
	require.NoError(t, json.Unmarshal([]byte(encoded), &verdict))
	require.Equal(t, mutationDiskCommitted, verdict.Status)
	require.Len(t, verdict.Snapshots, 1)
	require.Equal(t, "landed.go", verdict.Snapshots[0].Path)
	require.NotEmpty(t, verdict.Snapshots[0].NewSHA)

	// And the receipt it names must resolve.
	record, ok := s.mutationCommits.byReceipt(verdict.Snapshots[0].Receipt)
	require.True(t, ok)
	require.Equal(t, mutationDiskCommitted, record.diskStatus())
	actual, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, "package p\n", string(actual))
	t.Logf("timeout_commit_race: snapshots=%d persisted_writes=1 receipt=%s", len(verdict.Snapshots), verdict.Snapshots[0].Receipt)
}

// An abandoned handler that refused before its write must be reported as such,
// so the client knows a retry is safe.
func TestAbandonedCallReportsNotAppliedWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "refused.go")

	s := newMutationServer()
	s.ToolCallTimeout = 100 * time.Millisecond

	handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		<-ctx.Done() // the deadline fires first
		_, err := s.commitHeldFileMutationForTest(t, ctx, "write_file", "", "fp", "refused.go", target,
			[]byte("package p\n"), 0o644)
		require.Error(t, err)
		return mcp.NewToolResultText("unreachable"), nil
	}

	req := mcp.CallToolRequest{}
	req.Params.Name = "write_file"
	res, err := s.boundToolHandler(handler)(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsError)

	// The handler races the response; wait for it to reach its gate.
	require.Eventually(t, func() bool {
		record, ok := s.mutationCommits.recentForPath("refused.go")
		return ok && record.diskStatus() == mutationDiskNotApplied
	}, 2*time.Second, 10*time.Millisecond)

	_, statErr := os.Stat(target)
	require.True(t, os.IsNotExist(statErr), "the refused write must not exist")
}

// A read tool must keep the original liveness wording — the commit machinery
// adds nothing when nothing was mutated.
func TestAbandonedReadToolKeepsGenericMessage(t *testing.T) {
	s := newMutationServer()
	s.ToolCallTimeout = 80 * time.Millisecond
	handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		<-ctx.Done()
		return mcp.NewToolResultText("late"), nil
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = "search_symbols"

	res, err := s.boundToolHandler(handler)(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsError)
	text := resultText(res)
	require.Contains(t, text, "treat any side effect as unknown")
	require.NotContains(t, text, "mutation_commit=")
}

// --- Criterion: the response separates disk state from graph state ---------

func TestWriteFileResponseSeparatesDiskAndGraphStatus(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "fresh.txt")

	s := newMutationServer()
	res, err := s.handleWriteFile(context.Background(), writeFileRequest(map[string]any{
		"path": target, "content": "hello\n",
	}))
	require.NoError(t, err)

	payload := resultJSON(t, res)
	require.Equal(t, mutationDiskCommitted, payload["disk_status"])
	require.NotEmpty(t, payload["mutation_receipt"])
	// No indexer is attached, so the graph genuinely cannot be refreshed. That
	// is reported as stale — separately from the committed disk write, which is
	// the distinction the issue asks for.
	require.Equal(t, mutationGraphStale, payload["graph_status"])
	require.NotEmpty(t, payload["new_sha"])
}

// --- Criterion: a queryable receipt ----------------------------------------

func TestMutationStatusResolvesReceiptPathAndListing(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "queried.txt")

	s := newMutationServer()
	writeRes, err := s.handleWriteFile(context.Background(), writeFileRequest(map[string]any{
		"path": target, "content": "content\n",
	}))
	require.NoError(t, err)
	receipt, _ := resultJSON(t, writeRes)["mutation_receipt"].(string)
	require.NotEmpty(t, receipt)

	status := func(args map[string]any) map[string]any {
		req := mcp.CallToolRequest{}
		req.Params.Name = "mutation_status"
		req.Params.Arguments = args
		res, statusErr := s.handleMutationStatus(context.Background(), req)
		require.NoError(t, statusErr)
		return resultJSON(t, res)
	}

	byReceipt := status(map[string]any{"receipt": receipt})
	require.Equal(t, true, byReceipt["found"])
	require.Equal(t, mutationDiskCommitted, byReceipt["disk_status"])
	require.Equal(t, false, byReceipt["retry_safe"])
	require.Contains(t, byReceipt["guidance"], "do not re-apply")

	byPath := status(map[string]any{"path": target})
	require.Equal(t, receipt, byPath["receipt"])

	listing := status(map[string]any{})
	require.Equal(t, float64(1), listing["count"])

	unknown := status(map[string]any{"path": filepath.Join(dir, "never.txt")})
	require.Equal(t, false, unknown["found"])
	require.Equal(t, "unrecorded", unknown["disk_status"])
}

func TestMutationStatusUnknownReceiptIsLost(t *testing.T) {
	s := newMutationServer()
	req := mcp.CallToolRequest{}
	req.Params.Name = "mutation_status"
	req.Params.Arguments = map[string]any{"receipt": "commit-does-not-exist"}
	res, err := s.handleMutationStatus(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "lost", resultJSON(t, res)["state"])
}

// --- Criterion: retrying after a timeout is idempotent ---------------------

// The concrete failure from the issue: a call is abandoned, the client retries,
// and the same logical change lands twice. With a mutation_id the retry replays
// the original result and writes nothing.
func TestEditFileRetryWithMutationIDDoesNotDuplicate(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "fields.go")
	require.NoError(t, os.WriteFile(target, []byte("type T struct {\n\ta int\n}\n"), 0o644))

	s := newMutationServer()
	args := map[string]any{
		"path":        target,
		"old_string":  "\ta int\n",
		"new_string":  "\ta int\n\texistenceSet map[string]bool\n",
		"mutation_id": "add-existence-set",
	}

	first, err := s.handleEditFile(context.Background(), editFileRequest(args))
	require.NoError(t, err)
	firstPayload := resultJSON(t, first)
	require.Equal(t, "applied", firstPayload["status"])
	require.Nil(t, firstPayload["replayed"])

	afterFirst, err := os.ReadFile(target)
	require.NoError(t, err)

	// The client never saw the response and retries the identical edit.
	second, err := s.handleEditFile(context.Background(), editFileRequest(args))
	require.NoError(t, err)
	secondPayload := resultJSON(t, second)
	require.Equal(t, true, secondPayload["replayed"])
	require.Equal(t, firstPayload["new_sha"], secondPayload["new_sha"])
	require.Equal(t, firstPayload["mutation_receipt"], secondPayload["mutation_receipt"])

	afterSecond, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, string(afterFirst), string(afterSecond))
	require.Equal(t, 1, strings.Count(string(afterSecond), "existenceSet"),
		"the retry must not duplicate the field")
}

// Without a key the tools stay as they were — the retry re-applies. This is the
// documented boundary of the guarantee, asserted so it cannot drift silently.
func TestWriteFileRetryWithoutMutationIDStillWrites(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "unkeyed.txt")

	s := newMutationServer()
	req := writeFileRequest(map[string]any{"path": target, "content": "one\n"})
	_, err := s.handleWriteFile(context.Background(), req)
	require.NoError(t, err)

	second, err := s.handleWriteFile(context.Background(), writeFileRequest(map[string]any{
		"path": target, "content": "two\n",
	}))
	require.NoError(t, err)
	require.Nil(t, resultJSON(t, second)["replayed"])

	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "two\n", string(content))
}

// A key reused for a different edit is a caller bug, not a retry. Treating it
// as a new mutation would silently drop one of the two edits.
func TestMutationIDReusedForDifferentEditIsRefused(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "conflict.txt")
	require.NoError(t, os.WriteFile(target, []byte("a\nb\n"), 0o644))

	s := newMutationServer()
	_, err := s.handleEditFile(context.Background(), editFileRequest(map[string]any{
		"path": target, "old_string": "a", "new_string": "A", "mutation_id": "k1",
	}))
	require.NoError(t, err)

	res, err := s.handleEditFile(context.Background(), editFileRequest(map[string]any{
		"path": target, "old_string": "b", "new_string": "B", "mutation_id": "k1",
	}))
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, resultText(res), "already used for a different edit")

	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "A\nb\n", string(content), "the refused edit must not have been applied")
}

// Concurrent retries of one keyed mutation must write once. The path lock
// serialises them; the replay check runs inside it.
func TestConcurrentKeyedRetriesWriteOnce(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "race.txt")
	require.NoError(t, os.WriteFile(target, []byte("x\n"), 0o644))

	s := newMutationServer()
	args := map[string]any{
		"path": target, "old_string": "x", "new_string": "x\ny", "mutation_id": "once",
	}

	const callers = 8
	var wg sync.WaitGroup
	results := make([]map[string]any, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, callErr := s.handleEditFile(context.Background(), editFileRequest(args))
			if callErr == nil && res != nil && !res.IsError {
				var payload map[string]any
				if json.Unmarshal([]byte(resultText(res)), &payload) == nil {
					results[i] = payload
				}
			}
		}()
	}
	wg.Wait()

	applied := 0
	for _, payload := range results {
		require.NotNil(t, payload)
		if payload["replayed"] == nil {
			applied++
		}
	}
	require.Equal(t, 1, applied, "exactly one caller may perform the write")

	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "x\ny\n", string(content))
}

// --- Ledger mechanics ------------------------------------------------------

// A pending graph refresh must not read as pending forever: mutation_status
// re-reads the underlying watcher receipt before answering.
func TestMutationStatusRefreshesPendingGraphStatus(t *testing.T) {
	s := newMutationServer()
	record := s.beginMutationCommit(context.Background(), "edit_file", "", "fp", "pkg/a.go", "/abs/pkg/a.go")
	record.markCommitted("sha", 10)

	ticket := &mutationReceipt{id: "mutation-test", generation: 7, done: make(chan struct{})}
	s.mutationReceipts.Store(ticket.id, ticket)
	record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: ticket.id, Generation: 7})
	require.Equal(t, mutationGraphPending, record.snapshot().GraphStatus)

	// The watcher finishes after the response was already sent.
	ticket.result = indexer.MutationResult{RequestedGeneration: 7, AppliedGeneration: 7, Reindexed: true}
	ticket.completed = true
	close(ticket.done)

	payload := s.mutationStatusPayload(record)
	require.Equal(t, mutationGraphFresh, payload["graph_status"])
	require.Equal(t, mutationDiskCommitted, payload["disk_status"])
}

// TestMutationStatusMarksTerminalGraphStatus pins the distinction a caller
// cannot otherwise draw: only "pending" resolves on its own, so every other
// graph_status must announce itself as terminal or a caller will wait on it
// forever.
func TestMutationCommitListingKeepsEverySnapshotField(t *testing.T) {
	// mutationCommitListingPayload renders by hand, and the first version of
	// it silently dropped new_sha and bytes_written from a published payload.
	// Listing the expected keys here by hand would repeat the same mistake in
	// the test, so the expectation is derived from mutationCommitSnapshot
	// itself: whatever the struct marshals, the listing must publish, and
	// nothing beyond it except the flag the listing exists to add.
	const added = "graph_status_terminal"

	now := time.Now()
	for _, tc := range []struct {
		name   string
		record *mutationCommitRecord
	}{
		{"every field populated", &mutationCommitRecord{
			id: "commit-full", tool: "edit_file", key: "m-1",
			relPath: "pkg/a.go", absPath: "/abs/pkg/a.go",
			disk: mutationDiskCommitted, graph: mutationGraphFresh, graphRecorded: true,
			newSHA: "sha-abc", bytesWritten: 42, errText: "boom",
			startedAt: now, committedAt: now,
		}},
		// The omitempty half: a hand-rolled map can just as easily publish a
		// key the struct would have dropped, rendering "" where the caller
		// saw nothing before.
		{"only the always-present fields", &mutationCommitRecord{
			id: "commit-bare", disk: mutationDiskInFlight, graph: mutationGraphStale,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.record.snapshot())
			require.NoError(t, err)
			var marshalled map[string]any
			require.NoError(t, json.Unmarshal(raw, &marshalled))

			want := make([]string, 0, len(marshalled)+1)
			for key := range marshalled {
				want = append(want, key)
			}
			want = append(want, added)

			entries := mutationCommitListingPayload([]*mutationCommitRecord{tc.record})
			require.Len(t, entries, 1)
			got := make([]string, 0, len(entries[0]))
			for key := range entries[0] {
				got = append(got, key)
			}
			require.ElementsMatch(t, want, got,
				"the listing diverged from the snapshot it renders")
		})
	}

	// The two fields that were actually lost, asserted by value as well: a key
	// carrying the wrong content would satisfy the parity check above.
	record := &mutationCommitRecord{
		id: "commit-full", tool: "edit_file", relPath: "pkg/a.go",
		disk: mutationDiskCommitted, graph: mutationGraphFresh, graphRecorded: true,
		newSHA: "sha-abc", bytesWritten: 42, startedAt: now, committedAt: now,
	}
	entry := mutationCommitListingPayload([]*mutationCommitRecord{record})[0]
	require.Equal(t, "sha-abc", entry["new_sha"],
		"new_sha is how a caller tells which content actually landed")
	require.Equal(t, 42, entry["bytes_written"])
}

func TestMutationStatusTerminalForWritesThatNeverHappened(t *testing.T) {
	// markNotApplied and markFailed leave graph at the same "stale" seed an
	// in-flight record carries, but they are genuinely terminal: nothing was
	// written, so no reindex is coming. Terminality has to follow the recorded
	// flag rather than the status string, and these are the two cases where
	// the string alone would give the wrong answer in the safe-looking
	// direction.
	for _, tc := range []struct {
		name string
		mark func(*mutationCommitRecord)
	}{
		{"nothing was written", func(r *mutationCommitRecord) { r.markNotApplied(errors.New("refused")) }},
		{"the write failed", func(r *mutationCommitRecord) { r.markFailed(errors.New("disk full")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMutationServer()
			record := s.beginMutationCommit(context.Background(), "edit_file", "", "fp", "pkg/a.go", "/abs/pkg/a.go")
			tc.mark(record)

			payload := s.mutationStatusPayload(record)
			require.Equal(t, mutationGraphStale, payload["graph_status"])
			require.Equal(t, true, payload["graph_status_terminal"],
				"a mutation that never reached disk is waiting for nothing")
			require.Equal(t, true, payload["retry_safe"])
		})
	}
}

func TestMutationCommitListingCarriesGraphTerminality(t *testing.T) {
	// The listing is a second entry point onto the same records. Rendering
	// graph_status there without the flag hands an agent the reading this
	// whole change exists to stop.
	s := newMutationServer()
	inflight := s.beginMutationCommit(context.Background(), "edit_file", "", "fp-a", "pkg/a.go", "/abs/pkg/a.go")
	inflight.markCommitted("sha-a", 10)

	settled := s.beginMutationCommit(context.Background(), "edit_file", "", "fp-b", "pkg/b.go", "/abs/pkg/b.go")
	settled.markCommitted("sha-b", 10)
	settled.recordGraph(mutationReindexOutcome{})

	byPath := map[string]map[string]any{}
	for _, entry := range mutationCommitListingPayload([]*mutationCommitRecord{inflight, settled}) {
		path, _ := entry["path"].(string)
		byPath[path] = entry
	}
	require.Len(t, byPath, 2)
	require.Equal(t, false, byPath["pkg/a.go"]["graph_status_terminal"],
		"an in-flight record was listed as settled")
	require.Equal(t, true, byPath["pkg/b.go"]["graph_status_terminal"],
		"a recorded stale record was listed as still moving")
	require.Equal(t, mutationGraphStale, byPath["pkg/a.go"]["graph_status"])
	require.Equal(t, mutationGraphStale, byPath["pkg/b.go"]["graph_status"],
		"both render the same status string; only the flag separates them")
}

func TestMutationStatusMarksTerminalGraphStatus(t *testing.T) {
	cases := []struct {
		name string
		// unrecorded skips recordGraph, leaving the record in the state
		// beginMutationCommit created it in. No other case reaches that state,
		// which is why the flag could be wrong there while every recorded case
		// stayed green.
		unrecorded bool
		outcome    mutationReindexOutcome
		graph      string
		terminal   bool
		noteHas    string
	}{
		{"an edit still in flight is not terminal", true,
			mutationReindexOutcome{},
			mutationGraphStale, false, "not settled"},
		{"pending is the only value worth waiting on", false,
			mutationReindexOutcome{Pending: true, Receipt: "mutation-none", Generation: 1},
			mutationGraphPending, false, "resolves on its own"},
		{"fresh is terminal", false,
			mutationReindexOutcome{Reindexed: true},
			mutationGraphFresh, true, "has read these bytes"},
		{"stale is terminal and says so", false,
			mutationReindexOutcome{},
			mutationGraphStale, true, "reported back without confirming"},
		{"failed is terminal and says so", false,
			mutationReindexOutcome{Err: errors.New("context deadline exceeded")},
			mutationGraphFailed, true, "Waiting will not change it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newMutationServer()
			record := s.beginMutationCommit(context.Background(), "edit_file", "", "fp", "pkg/a.go", "/abs/pkg/a.go")
			record.markCommitted("sha", 10)
			if tc.outcome.Pending {
				pendingFreshnessReceipt(s, tc.outcome.Receipt, "", record.absPath, tc.outcome.Generation)
			}
			if !tc.unrecorded {
				record.recordGraph(tc.outcome)
			}

			payload := s.mutationStatusPayload(record)
			require.Equal(t, tc.graph, payload["graph_status"])
			require.Equal(t, tc.terminal, payload["graph_status_terminal"],
				"graph_status %q reported the wrong terminality", tc.graph)
			note, _ := payload["graph_note"].(string)
			require.Contains(t, note, tc.noteHas)
		})
	}
}

// TestMutationStatusGuidanceDoesNotPromiseProgress guards the sentence that
// sent a caller into an unbounded wait: a committed write must not assert
// that a non-fresh graph is still catching up, because stale and failed are
// terminal.
func TestMutationStatusGuidanceDoesNotPromiseProgress(t *testing.T) {
	guidance := mutationStatusGuidance(mutationDiskCommitted)
	require.NotContains(t, guidance, "still catching up")
	require.Contains(t, guidance, "graph_status_terminal")
}

func TestMutationLedgerEvictsOldestPastCap(t *testing.T) {
	s := newMutationServer()
	for i := range maxMutationCommits + 10 {
		s.beginMutationCommit(context.Background(), "write_file", "", "fp",
			fmt.Sprintf("f%d.go", i), fmt.Sprintf("/abs/f%d.go", i))
	}
	s.mutationCommits.mu.Lock()
	held := len(s.mutationCommits.ordered)
	indexed := len(s.mutationCommits.byID)
	s.mutationCommits.mu.Unlock()

	require.LessOrEqual(t, held, maxMutationCommits)
	require.Equal(t, held, indexed, "the id index must not outlive the ordered list")

	_, ok := s.mutationCommits.recentForPath("f0.go")
	require.False(t, ok, "the oldest record must have been evicted")
	_, ok = s.mutationCommits.recentForPath(fmt.Sprintf("f%d.go", maxMutationCommits+9))
	require.True(t, ok, "the newest record must survive")
}

func TestGraphStatusForCoversEveryOutcome(t *testing.T) {
	require.Equal(t, mutationGraphFailed, graphStatusFor(mutationReindexOutcome{Err: context.Canceled}))
	require.Equal(t, mutationGraphPending, graphStatusFor(mutationReindexOutcome{Pending: true}))
	require.Equal(t, mutationGraphFresh, graphStatusFor(mutationReindexOutcome{Reindexed: true}))
	require.Equal(t, mutationGraphStale, graphStatusFor(mutationReindexOutcome{}))
}

// --- Multi-file writes -----------------------------------------------------

// A coordinated rename must not keep writing files after its request is dead.
// Grinding on would spread a half-applied rename across more files than
// necessary; stopping leaves receipts that say exactly how far it got.
func TestRenameStopsWritingOnceCancelled(t *testing.T) {
	dir := t.TempDir()
	writes := make([]*renameFileWrite, 0, 3)
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		abs := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(abs, []byte("package p // old\n"), 0o644))
		writes = append(writes, &renameFileWrite{
			RelPath: name, AbsPath: abs, New: []byte("package p // new\n"), NewSHA: "sha-" + name,
		})
	}

	s := newMutationServer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Let the first file commit, then kill the request inside the second.
	var seen int
	s.mutationPreCommitHook = func(*mutationCommitRecord) {
		seen++
		if seen == 2 {
			cancel()
		}
	}

	paths := make([]string, len(writes))
	for i, w := range writes {
		paths[i] = w.AbsPath
	}
	heldCtx, releasePaths, err := acquireMutationPaths(ctx, paths)
	require.NoError(t, err)
	defer releasePaths()
	results := s.commitRenameWrites(heldCtx, writes, releasePaths)
	require.Len(t, results, 3, "the rename must report every file, with unattempted files marked not_applied")
	require.Equal(t, "applied", results[0]["status"])
	require.Equal(t, mutationDiskCommitted, results[0]["disk_status"])
	require.Equal(t, "failed", results[1]["status"])
	require.Equal(t, mutationDiskNotApplied, results[1]["disk_status"])
	require.Equal(t, "not_applied", results[2]["status"])
	require.Equal(t, mutationDiskNotApplied, results[2]["disk_status"])
	require.Equal(t, 0, results[2]["bytes_written"])
	_, hasReceipt := results[2]["mutation_receipt"]
	require.False(t, hasReceipt, "unattempted file must not mint a commit receipt")

	first, err := os.ReadFile(writes[0].AbsPath)
	require.NoError(t, err)
	require.Equal(t, "package p // new\n", string(first))
	for _, w := range writes[1:] {
		content, readErr := os.ReadFile(w.AbsPath)
		require.NoError(t, readErr)
		require.Equal(t, "package p // old\n", string(content), "%s must be untouched", w.RelPath)
	}
}
