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
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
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

func TestBatchEditSchemaAdvertisesAtomicStatusProtocol(t *testing.T) {
	g := graph.New()
	s := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	legacy, ok := s.facades.legacy("batch_edit")
	if !ok {
		t.Fatal("batch_edit is not registered in the facade registry")
	}
	properties := legacy.tool.InputSchema.Properties
	for _, name := range []string{"edits", "transaction_id", "status_only", "dry_run"} {
		if _, ok := properties[name]; !ok {
			t.Fatalf("batch_edit schema is missing %q", name)
		}
	}
	for _, name := range legacy.tool.InputSchema.Required {
		if name == "edits" {
			t.Fatal("edits must be optional at schema level so status-only calls validate")
		}
	}
	if !strings.Contains(legacy.tool.Description, "restores all touched files") || !strings.Contains(legacy.tool.Description, "daemon restart") {
		t.Fatalf("batch_edit description does not state atomic/durable behavior: %q", legacy.tool.Description)
	}
	for _, operation := range []string{"edit_symbol", "edit_file", "move_file", "delete_file"} {
		if !strings.Contains(legacy.tool.Description, operation) {
			t.Fatalf("batch_edit description does not advertise %s: %q", operation, legacy.tool.Description)
		}
	}
}

func TestAtomicBatchEditFileThroughSymlinkPreservesTargetPermissions(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("symlink creation is not reliably available on Windows CI")
	}
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir := t.TempDir()
	target := writeAtomicBatchFixture(t, dir, "target.txt", "before\n")
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(link, "before", "after"),
	}, "edit-file-symlink-permissions")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" {
		t.Fatalf("receipt = %+v", receipt)
	}
	info, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("replacement permissions = %04o, want 0600", got)
	}
	if got := readAtomicBatchFixture(t, link); got != "after\n" {
		t.Fatalf("replacement content = %q", got)
	}
}

func TestBatchTransactionDefaultIDsAreUnique(t *testing.T) {
	first, err := normalizeBatchTransactionID("")
	if err != nil {
		t.Fatal(err)
	}
	second, err := normalizeBatchTransactionID("")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("default transaction IDs collided: %q", first)
	}
	explicit, err := normalizeBatchTransactionID("caller-key")
	if err != nil || explicit != "caller-key" {
		t.Fatalf("explicit id = %q, err=%v", explicit, err)
	}
}

func TestAtomicBatchSameFileIsSequentialAndIdempotent(t *testing.T) {
	var scheduled atomic.Int64
	s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
	s.editAckMode = config.EditAckFull
	dir := t.TempDir()
	path := writeAtomicBatchFixture(t, dir, "same.txt", "alpha beta\n")
	edits := []batchEditItem{
		atomicFileEdit(path, "alpha", "ALPHA"),
		atomicFileEdit(path, "beta", "BETA"),
	}
	var writes atomic.Int64
	s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		writes.Add(1)
		return agents.AtomicWriteFile(path, content, mode)
	}

	receipt, err := s.runBatchTransaction(context.Background(), edits, "same-file")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" || receipt.DiskStatus != "committed" || receipt.GraphStatus != "fresh" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if got := readAtomicBatchFixture(t, path); got != "ALPHA BETA\n" {
		t.Fatalf("content = %q", got)
	}
	if len(receipt.Files) != 1 || receipt.Summary["applied"] != 2 {
		t.Fatalf("files/summary = %d %+v", len(receipt.Files), receipt.Summary)
	}
	if writes.Load() != 1 || scheduled.Load() != 1 {
		t.Fatalf("writes=%d scheduled=%d, want one physical commit and one reindex", writes.Load(), scheduled.Load())
	}

	retry, err := s.runBatchTransaction(context.Background(), edits, "same-file")
	if err != nil {
		t.Fatal(err)
	}
	if retry.TransactionID != receipt.TransactionID || writes.Load() != 1 || scheduled.Load() != 1 {
		t.Fatalf("idempotent retry wrote or reindexed again: receipt=%+v writes=%d scheduled=%d", retry, writes.Load(), scheduled.Load())
	}
	_, err = s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(path, "ALPHA", "different"),
	}, "same-file")
	if err == nil || !strings.Contains(err.Error(), "different edit payload") {
		t.Fatalf("payload conflict error = %v", err)
	}

	// Idempotency is durable, not just daemon-local.
	restarted := &Server{editAckMode: config.EditAckFull, watcher: mutationTestWatcher{}, session: newSessionState()}
	restarted.batchWriteOverride = func(string, []byte, os.FileMode) error {
		t.Fatal("durable retry attempted a write")
		return nil
	}
	persisted, err := restarted.runBatchTransaction(context.Background(), edits, "same-file")
	if err != nil || persisted.Status != "committed" || persisted.GraphStatus != "fresh" {
		t.Fatalf("persisted retry = %+v, err=%v", persisted, err)
	}
}

func TestAtomicBatchConcurrentIdempotencyWritesOnce(t *testing.T) {
	var scheduled atomic.Int64
	s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
	s.editAckMode = config.EditAckFull
	path := writeAtomicBatchFixture(t, t.TempDir(), "concurrent.txt", "old\n")
	edits := []batchEditItem{atomicFileEdit(path, "old", "new")}
	var writes atomic.Int64
	s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		writes.Add(1)
		return agents.AtomicWriteFile(path, content, mode)
	}

	const callers = 12
	start := make(chan struct{})
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			receipt, err := s.runBatchTransaction(context.Background(), edits, "concurrent-key")
			if err == nil && (receipt.Status != "committed" || receipt.GraphStatus != "fresh") {
				err = fmt.Errorf("unexpected receipt: %+v", receipt)
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if writes.Load() != 1 || scheduled.Load() != 1 {
		t.Fatalf("concurrent retries wrote=%d scheduled=%d, want 1/1", writes.Load(), scheduled.Load())
	}
	if got := readAtomicBatchFixture(t, path); got != "new\n" {
		t.Fatalf("content = %q", got)
	}
}

func TestBatchTransactionPublishCopiesReceiptStorage(t *testing.T) {
	state := &batchTransactionState{done: make(chan struct{})}
	completedAt := time.Now().UTC()
	original := completedAt
	published := batchTransactionReceipt{
		Status:      "prepared",
		Results:     []batchEditResult{{FilePath: "a.txt", Status: "validated"}},
		Files:       []batchTransactionFile{{Path: "/tmp/a.txt"}},
		Summary:     map[string]int{"total": 1},
		CompletedAt: &completedAt,
	}
	state.publish(published, false)

	// A publisher goes on mutating its own receipt after publishing; none of
	// that may reach the state, which concurrent readers snapshot under RLock.
	published.Results[0].Status = "applied"
	published.Files[0].ReindexReceipt = "receipt-1"
	published.Summary["total"] = 99
	*published.CompletedAt = completedAt.Add(time.Hour) // also rewrites completedAt

	stored := state.snapshot()
	if stored.Results[0].Status != "validated" {
		t.Errorf("Results storage is shared with the publisher: %q", stored.Results[0].Status)
	}
	if stored.Files[0].ReindexReceipt != "" {
		t.Errorf("Files storage is shared with the publisher: %q", stored.Files[0].ReindexReceipt)
	}
	if stored.Summary["total"] != 1 {
		t.Errorf("Summary map is shared with the publisher: %d", stored.Summary["total"])
	}
	if !stored.CompletedAt.Equal(original) {
		t.Errorf("CompletedAt is shared with the publisher: %s", stored.CompletedAt)
	}

	// The snapshot side owes the same isolation in the other direction.
	stored.Results[0].Status = "failed"
	stored.Summary["total"] = 7
	if again := state.snapshot(); again.Results[0].Status != "validated" || again.Summary["total"] != 1 {
		t.Errorf("snapshot storage is shared with the state: %+v", again)
	}
}

func TestAtomicBatchSnapshotIsolatedFromCommitInProgress(t *testing.T) {
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	s.editAckMode = config.EditAckFull
	path := writeAtomicBatchFixture(t, t.TempDir(), "isolated.txt", "old\n")
	edits := []batchEditItem{atomicFileEdit(path, "old", "new")}
	fingerprint := batchEditFingerprint(edits)

	committing := make(chan struct{})
	s.batchWriteOverride = func(target string, content []byte, mode os.FileMode) error {
		// Signalled without waiting on the reader: a back-edge would order the
		// commit loop's writes behind the reader's loads and hide the race.
		close(committing)
		return agents.AtomicWriteFile(target, content, mode)
	}

	stop := make(chan struct{})
	torn := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-committing
		for {
			select {
			case <-stop:
				return
			default:
			}
			// The call path the race detector reported: an idempotent retry
			// classifies the in-flight transaction by snapshotting its receipt.
			state, _, err := s.loadOrCreateBatchTransaction(context.Background(), "isolated-key", fingerprint)
			if err != nil {
				continue
			}
			observed := state.snapshot()
			if observed.Status == "committed" {
				continue
			}
			for _, result := range observed.Results {
				if result.Status == "applied" {
					select {
					case torn <- fmt.Sprintf("status %q carried an applied result", observed.Status):
					default:
					}
					return
				}
			}
		}
	}()

	receipt, err := s.runBatchTransaction(context.Background(), edits, "isolated-key")
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" || receipt.GraphStatus != "fresh" {
		t.Fatalf("receipt = %+v", receipt)
	}
	select {
	case message := <-torn:
		t.Fatalf("reader observed a receipt the committer was still mutating: %s", message)
	default:
	}
}

func TestAtomicBatchPreflightFailureWritesNothing(t *testing.T) {
	var scheduled atomic.Int64
	s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
	dir := t.TempDir()
	a := writeAtomicBatchFixture(t, dir, "a.txt", "one\n")
	b := writeAtomicBatchFixture(t, dir, "b.txt", "two\n")
	var writes atomic.Int64
	s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		writes.Add(1)
		return agents.AtomicWriteFile(path, content, mode)
	}

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(a, "one", "ONE"),
		atomicFileEdit(b, "missing", "TWO"),
	}, "preflight")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "aborted" || receipt.DiskStatus != "unchanged" || receipt.GraphStatus != "not_started" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if writes.Load() != 0 || scheduled.Load() != 0 {
		t.Fatalf("writes=%d scheduled=%d", writes.Load(), scheduled.Load())
	}
	if readAtomicBatchFixture(t, a) != "one\n" || readAtomicBatchFixture(t, b) != "two\n" {
		t.Fatal("preflight failure changed disk")
	}
}

func TestAtomicBatchCommitFailureRollsBackEveryFile(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failAt     int64
		afterWrite bool
	}{
		{name: "second-before-write", failAt: 2},
		{name: "second-after-write", failAt: 2, afterWrite: true},
		{name: "third-before-write", failAt: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var scheduled atomic.Int64
			s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
			dir := t.TempDir()
			paths := []string{
				writeAtomicBatchFixture(t, dir, "a.txt", "a0\n"),
				writeAtomicBatchFixture(t, dir, "b.txt", "b0\n"),
				writeAtomicBatchFixture(t, dir, "c.txt", "c0\n"),
			}
			edits := make([]batchEditItem, 0, len(paths))
			for i, path := range paths {
				edits = append(edits, atomicFileEdit(path, fmt.Sprintf("%c0", 'a'+i), fmt.Sprintf("%c1", 'a'+i)))
			}
			var calls atomic.Int64
			s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
				call := calls.Add(1)
				if call == tc.failAt && !tc.afterWrite {
					return errors.New("injected commit failure")
				}
				if err := agents.AtomicWriteFile(path, content, mode); err != nil {
					return err
				}
				if call == tc.failAt {
					return errors.New("injected post-write failure")
				}
				return nil
			}

			receipt, err := s.runBatchTransaction(context.Background(), edits, "rollback-"+tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Status != "aborted" || receipt.DiskStatus != "rolled_back" || receipt.GraphStatus != "not_started" {
				t.Fatalf("receipt = %+v", receipt)
			}
			if receipt.Summary["failed"] != 1 || receipt.Summary["applied"] != 0 {
				t.Fatalf("summary = %+v", receipt.Summary)
			}
			for i, path := range paths {
				want := fmt.Sprintf("%c0\n", 'a'+i)
				if got := readAtomicBatchFixture(t, path); got != want {
					t.Fatalf("%s = %q, want rollback %q", path, got, want)
				}
			}
			if scheduled.Load() != 0 {
				t.Fatalf("rolled-back batch scheduled %d reindexes", scheduled.Load())
			}
		})
	}
}

func TestAtomicBatchCancellationBoundaries(t *testing.T) {
	t.Run("before-commit", func(t *testing.T) {
		var scheduled atomic.Int64
		s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
		s.editAckMode = config.EditAckFull
		path := writeAtomicBatchFixture(t, t.TempDir(), "cancel.txt", "before\n")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		receipt, err := s.runBatchTransaction(ctx, []batchEditItem{atomicFileEdit(path, "before", "after")}, "cancel-before")
		if err != nil {
			t.Fatal(err)
		}
		if receipt.Status != "aborted" || receipt.DiskStatus != "unchanged" || readAtomicBatchFixture(t, path) != "before\n" {
			t.Fatalf("receipt/content = %+v %q", receipt, readAtomicBatchFixture(t, path))
		}
		if scheduled.Load() != 0 {
			t.Fatalf("scheduled = %d", scheduled.Load())
		}
	})

	t.Run("after-first-commit", func(t *testing.T) {
		var scheduled atomic.Int64
		s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
		s.editAckMode = config.EditAckFull
		dir := t.TempDir()
		a := writeAtomicBatchFixture(t, dir, "a.txt", "a0\n")
		b := writeAtomicBatchFixture(t, dir, "b.txt", "b0\n")
		ctx, cancel := context.WithCancel(context.Background())
		var calls atomic.Int64
		s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
			if err := agents.AtomicWriteFile(path, content, mode); err != nil {
				return err
			}
			if calls.Add(1) == 1 {
				cancel()
			}
			return nil
		}
		receipt, err := s.runBatchTransaction(ctx, []batchEditItem{
			atomicFileEdit(a, "a0", "a1"), atomicFileEdit(b, "b0", "b1"),
		}, "cancel-after")
		if err != nil {
			t.Fatal(err)
		}
		if receipt.Status != "committed" || receipt.GraphStatus != "fresh" {
			t.Fatalf("receipt = %+v", receipt)
		}
		if readAtomicBatchFixture(t, a) != "a1\n" || readAtomicBatchFixture(t, b) != "b1\n" {
			t.Fatal("cancellation interrupted an in-progress atomic commit")
		}
		if scheduled.Load() != 2 {
			t.Fatalf("scheduled = %d, want both files", scheduled.Load())
		}
	})
}

// batchDeadlineTestTimeout is the tool deadline of the deadline-order tests
// below, which run in a synctest bubble. The bubble clock moves only when every
// goroutine in it is durably blocked: running code and file I/O never move it,
// but a timed wait inside the batch does, such as the Windows sharing-violation
// retry of an atomic write (up to 3s while a scanner holds the file). Fake time
// costs nothing, so the deadline sits well above that and fires once the handler
// is parked on the test's barrier.
const batchDeadlineTestTimeout = time.Minute

func TestFacadeBatchDeadlineReconcilesByTransactionID(t *testing.T) {
	for _, tc := range []struct {
		name, blockedDisk, blockedGraph, finalDisk, finalGraph string
		block                                                  func(string, []byte) bool
	}{
		{"before-commit", "unchanged", "not_started", "unchanged", "not_started", func(path string, _ []byte) bool {
			return filepath.Base(path) == "before-0000.bin"
		}},
		{"after-commit", "committed", "pending", "committed", "failed", func(path string, contents []byte) bool {
			return filepath.Base(path) == "manifest.json" && strings.Contains(string(contents), `"disk_status": "committed"`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			// The process-wide idle-heap release outlives a request; inside the bubble it
			// would be a goroutine left running when the bubble ends.
			t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
			synctest.Test(t, func(t *testing.T) {
				s, root := setupTestServer(t)
				t.Cleanup(s.DrainBackground)
				s.editAckMode = config.EditAckFull
				s.ToolCallTimeout = batchDeadlineTestTimeout
				var scheduled, writes atomic.Int64
				s.watcher = mutationTestWatcher{scheduled: &scheduled, scheduleErr: errors.New("publication refused")}
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				// A failure before the barrier opens must not leave the batch to resume
				// after the fixture is gone: release it and wait for its outcome first.
				t.Cleanup(func() {
					unblock()
					if state, ok := s.batchTransactions.Load(tc.name); ok {
						<-state.(*batchTransactionState).done
					}
				})
				var barrier sync.Once
				var enteredAt time.Time
				s.batchDurabilityOverride = &batchDurabilityOps{writeFile: func(path string, data []byte, mode os.FileMode) error {
					if tc.block(path, data) {
						barrier.Do(func() { enteredAt = time.Now(); close(entered); <-release })
					}
					return durableAtomicWriteFile(path, data, mode)
				}}
				s.batchWriteOverride = func(path string, data []byte, mode os.FileMode) error {
					writes.Add(1)
					return durableAtomicWriteFile(path, data, mode)
				}
				a := writeAtomicBatchFixture(t, root, "deadline-a.txt", "before\n")
				b := writeAtomicBatchFixture(t, root, "deadline-b.txt", "before\n")
				args := map[string]any{
					"operation": "batch", "options": map[string]any{"transaction_id": tc.name},
					"changes": []any{
						map[string]any{"op": "edit_file", "path": a, "old_string": "before", "new_string": "after"},
						map[string]any{"op": "edit_file", "path": b, "old_string": "before", "new_string": "after"},
					},
				}
				call := facadeFrameCaller(t, s, t.Context())
				expiry := time.Now().Add(s.ToolCallTimeout)
				result := call(1, "edit", args)
				require.True(t, result.IsError, toolResultText(result))
				select {
				case <-entered:
				default:
					t.Fatal("request did not reach the deadline barrier")
				}
				require.True(t, enteredAt.Before(expiry), "barrier reached %v after the deadline", enteredAt.Sub(expiry))
				require.Contains(t, toolResultText(result), `batch_transaction={"transaction_id":"`+tc.name+`"}`)
				require.Contains(t, toolResultText(result), "query change.receipt")
				lookup := map[string]any{"operation": "receipt", "options": map[string]any{"transaction_id": tc.name}}
				status := unmarshalResult(t, call(2, "change", lookup))
				require.Equal(t, tc.name, status["transaction_id"])
				require.Equal(t, tc.blockedDisk, status["disk_status"])
				require.Equal(t, tc.blockedGraph, status["graph_status"])
				require.Zero(t, scheduled.Load(), "status must not admit publication")
				want, wantWrites := "before\n", int64(0)
				if tc.finalDisk == "committed" {
					want, wantWrites = "after\n", 2
				}
				require.Equal(t, want, readAtomicBatchFixture(t, a))
				require.Equal(t, want, readAtomicBatchFixture(t, b))
				unblock()
				replay := unmarshalResult(t, call(3, "edit", args))
				require.Equal(t, tc.finalDisk, replay["disk_status"])
				require.Equal(t, tc.finalGraph, replay["graph_status"])
				status = unmarshalResult(t, call(4, "change", lookup))
				require.Equal(t, tc.finalGraph, status["graph_status"])
				require.Equal(t, wantWrites, writes.Load(), "same-ID replay must not execute a second batch")
				require.Equal(t, wantWrites, scheduled.Load(), "status and replay must not re-admit failed tickets")
			})
		})
	}
}

func TestFacadeBatchLostReplyAfterCompletionReplaysOriginal(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	// The process-wide idle-heap release outlives a request; inside the bubble it
	// would be a goroutine left running when the bubble ends.
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	synctest.Test(t, func(t *testing.T) {
		s, root := setupTestServer(t)
		t.Cleanup(s.DrainBackground)
		s.editAckMode = config.EditAckFull
		s.ToolCallTimeout = batchDeadlineTestTimeout
		s.watcher = mutationTestWatcher{}
		path := writeAtomicBatchFixture(t, root, "lost-reply.txt", "before\n")
		var writes atomic.Int64
		s.batchWriteOverride = func(path string, data []byte, mode os.FileMode) error {
			writes.Add(1)
			// The write takes fake time, so the original completes after it started.
			time.Sleep(time.Millisecond)
			return durableAtomicWriteFile(path, data, mode)
		}
		options := map[string]any{"transaction_id": "lost-reply"}
		change := map[string]any{"op": "edit_file", "path": path, "old_string": "before", "new_string": "after"}
		args := map[string]any{"operation": "batch", "options": options, "changes": []any{change}, "commit_evidence": "v1"}
		req := mcpgo.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "edit", args
		completed, release, exited := make(chan *mcpgo.CallToolResult, 1), make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		// A failure before release must not leave the handler to resume after the
		// fixture is gone: release it and wait for it to exit first. A busy refusal
		// never starts it.
		var started atomic.Bool
		t.Cleanup(func() {
			unblock()
			if started.Load() {
				<-exited
			}
		})
		var doneAt, expiry time.Time
		var doneErr error
		result, err := s.runBoundToolHandler(t.Context(), req, func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			started.Store(true)
			defer close(exited)
			reply, err := s.handleFacade(ctx, "edit", req)
			doneAt, doneErr = time.Now(), ctx.Err()
			expiry, _ = ctx.Deadline()
			completed <- reply
			<-release
			return reply, err
		})
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Contains(t, toolResultText(result), `batch_transaction={"transaction_id":"lost-reply"}`)
		var originalCompletedAt any
		select {
		case original := <-completed:
			require.NoError(t, doneErr, "the batch completed after its deadline")
			require.True(t, doneAt.Before(expiry), "completion %v after the deadline", doneAt.Sub(expiry))
			require.NotNil(t, original.Meta)
			require.Contains(t, original.Meta.AdditionalFields, batchHandoffMeta)
			if result.Meta != nil {
				require.NotContains(t, result.Meta.AdditionalFields, batchHandoffMeta)
			}
			receipt := unmarshalResult(t, original)
			stamp := func(key string) time.Time {
				value, _ := receipt[key].(string)
				at, err := time.Parse(time.RFC3339Nano, value)
				require.NoError(t, err, key)
				return at
			}
			require.True(t, stamp("completed_at").After(stamp("started_at")), "the original must complete after it started")
			originalCompletedAt = receipt["completed_at"]
		default:
			t.Fatal("completion did not precede the lost reply")
		}
		unblock()
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Fatal("abandoned reply did not drain")
		}
		call := facadeFrameCaller(t, s, t.Context())
		status := unmarshalResult(t, call(1, "change", map[string]any{"operation": "receipt", "options": options}))
		require.Equal(t, "committed", status["disk_status"])
		require.Equal(t, "fresh", status["graph_status"])
		require.Equal(t, originalCompletedAt, status["completed_at"])
		// A replay that re-stamped its completion would now differ from the original.
		time.Sleep(time.Millisecond)
		retried := call(2, "edit", args)
		require.NotNil(t, retried.Meta, toolResultText(retried))
		require.NotContains(t, retried.Meta.AdditionalFields, batchHandoffMeta)
		replay := unmarshalResult(t, retried)
		require.Equal(t, originalCompletedAt, replay["completed_at"])
		require.Equal(t, status["fingerprint"], replay["fingerprint"])
		change["new_string"] = "different"
		conflict := call(3, "edit", args)
		require.True(t, conflict.IsError)
		require.Contains(t, toolResultText(conflict), "different edit payload")
		require.EqualValues(t, 1, writes.Load())
		require.Equal(t, "after\n", readAtomicBatchFixture(t, path))
	})
}

func TestBatchGeneratedIDSurvivesDeadline(t *testing.T) {
	for _, toolName := range []string{"edit", "batch_edit"} {
		t.Run(toolName, func(t *testing.T) {
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			// The process-wide idle-heap release outlives a request; inside the bubble it
			// would be a goroutine left running when the bubble ends.
			t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
			synctest.Test(t, func(t *testing.T) {
				s, root := setupTestServer(t)
				t.Cleanup(s.DrainBackground)
				s.editAckMode = config.EditAckFull
				s.ToolCallTimeout = batchDeadlineTestTimeout
				s.watcher = mutationTestWatcher{}
				path := writeAtomicBatchFixture(t, root, "optional-id.txt", "before\n")
				edits := []any{map[string]any{"op": "edit_file", "path": path, "old_string": "before", "new_string": "after"}}
				req := mcpgo.CallToolRequest{}
				req.Params.Name = toolName
				args := map[string]any{"edits": edits}
				apply := s.handleAtomicBatchEdit
				if toolName == "edit" {
					args = map[string]any{"operation": "batch", "changes": edits, "options": map[string]any{"transaction_id": " "}}
					apply = func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
						return s.handleFacade(ctx, "edit", req)
					}
				}
				req.Params.Arguments = args
				type outcome struct {
					result *mcpgo.CallToolResult
					err    error
				}
				completed := make(chan outcome, 1)
				release, exited := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				// A failure before release must not leave the handler to resume after the
				// fixture is gone: release it and wait for it to exit first. A busy refusal
				// never starts it.
				var started atomic.Bool
				t.Cleanup(func() {
					unblock()
					if started.Load() {
						<-exited
					}
				})
				var doneAt, expiry time.Time
				var doneErr error
				deadline, err := s.runBoundToolHandler(t.Context(), req, func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
					started.Store(true)
					defer close(exited)
					result, err := apply(ctx, req)
					doneAt, doneErr = time.Now(), ctx.Err()
					expiry, _ = ctx.Deadline()
					completed <- outcome{result, err}
					<-release
					return result, err
				})
				require.NoError(t, err)
				require.True(t, deadline.IsError, toolResultText(deadline))
				var applied outcome
				select {
				case applied = <-completed:
					require.NoError(t, doneErr, "the batch completed after its deadline")
					require.True(t, doneAt.Before(expiry), "completion %v after the deadline", doneAt.Sub(expiry))
				default:
					t.Fatal("batch did not complete before the response barrier")
				}
				unblock()
				select {
				case <-exited:
				case <-time.After(time.Second):
					t.Fatal("abandoned reply did not drain")
				}
				require.NoError(t, applied.err)
				require.False(t, applied.result.IsError, toolResultText(applied.result))
				payload := unmarshalResult(t, applied.result)
				id, _ := payload["transaction_id"].(string)
				require.NotEmpty(t, id)
				_, tail, ok := strings.Cut(toolResultText(deadline), "batch_transaction=")
				require.True(t, ok)
				var ref map[string]string
				require.NoError(t, json.Unmarshal([]byte(tail), &ref))
				require.Equal(t, id, ref["transaction_id"])
				call := facadeFrameCaller(t, s, t.Context())
				status := unmarshalResult(t, call(1, "change", map[string]any{"operation": "receipt", "options": map[string]any{"transaction_id": id}}))
				require.Equal(t, "committed", status["disk_status"])
				require.Equal(t, "after\n", readAtomicBatchFixture(t, path))
			})
		})
	}
}

func TestAtomicBatchPendingSettlerJoinsBackgroundDrain(t *testing.T) {
	done := make(chan indexer.MutationResult, 1)
	s := newAtomicBatchTestServer(t, mutationTestWatcher{done: done, generation: 7})
	s.mutationReindexWait = 5 * time.Millisecond
	path := writeAtomicBatchFixture(t, t.TempDir(), "pending.txt", "old\n")
	receipt, err := s.runBatchTransaction(t.Context(), []batchEditItem{atomicFileEdit(path, "old", "new")}, "drained-settler")
	require.NoError(t, err)
	require.Equal(t, "pending", receipt.GraphStatus)
	value, ok := s.batchTransactions.Load("drained-settler")
	require.True(t, ok)
	state := value.(*batchTransactionState)
	require.True(t, state.ownsPublication(), "a live settler owns the pending ticket")

	// Shutdown joins the settler, so no journal write can follow it. The
	// journal stays pending and a replay with the same ID re-admits it.
	s.DrainBackground()
	require.False(t, state.ownsPublication(), "the settler outlived DrainBackground")
	close(done)
}

func TestAtomicBatchTestServerJoinsSettlerBeforeCleanup(t *testing.T) {
	done := make(chan indexer.MutationResult, 1)
	var s *Server
	t.Run("local ack leaves graph pending", func(t *testing.T) {
		s = newAtomicBatchTestServer(t, mutationTestWatcher{done: done, generation: 7})
		path := writeAtomicBatchFixture(t, t.TempDir(), "pending.txt", "old\n")
		receipt, err := s.runBatchTransaction(t.Context(), []batchEditItem{atomicFileEdit(path, "old", "new")}, "helper-drain")
		require.NoError(t, err)
		require.Equal(t, "pending", receipt.GraphStatus)
	})
	value, ok := s.batchTransactions.Load("helper-drain")
	require.True(t, ok)
	owned := value.(*batchTransactionState).ownsPublication()
	s.DrainBackground()
	close(done)
	require.False(t, owned, "the settler outlived its test and could write into the removed journal directory")
}

func TestAtomicBatchPendingGraphReceiptCompletesWithoutDuplicateAdmission(t *testing.T) {
	for _, mode := range []config.EditAckMode{config.EditAckLocal, config.EditAckFull} {
		t.Run(string(mode), func(t *testing.T) { testPendingGraphReceipt(t, mode) })
	}
}

func testPendingGraphReceipt(t *testing.T, mode config.EditAckMode) {
	t.Helper()
	done := make(chan indexer.MutationResult, 1)
	var scheduled atomic.Int64
	s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled, done: done, generation: 7})
	s.editAckMode = mode
	path := writeAtomicBatchFixture(t, t.TempDir(), "pending.txt", "old\n")
	edits := []batchEditItem{atomicFileEdit(path, "old", "new")}
	receipt, err := s.runBatchTransaction(context.Background(), edits, "pending-graph")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" || receipt.GraphStatus != "pending" || len(receipt.Files) != 1 || receipt.Files[0].ReindexReceipt == "" {
		t.Fatalf("pending receipt = %+v", receipt)
	}

	// A full ACK can return at its deadline just before the worker hands
	// the tickets to the settler. Model expiry only after that handoff.
	value, ok := s.batchTransactions.Load(receipt.TransactionID)
	require.True(t, ok)
	state := value.(*batchTransactionState)
	require.Eventually(t, func() bool {
		return state.snapshot().CompletedAt != nil && state.ownsPublication()
	}, time.Second, time.Millisecond)
	s.mutationReceipts.Delete(receipt.Files[0].ReindexReceipt)
	stillOwned, err := s.batchTransactionStatus(t.Context(), "pending-graph")
	require.NoError(t, err)
	require.Equal(t, "pending", stillOwned.GraphStatus)
	done <- indexer.MutationResult{RequestedGeneration: 7, AppliedGeneration: 8, Reindexed: true}
	close(done)
	// A later daemon must see the final graph outcome without a live ticket or
	// a status call that repairs the journal as a side effect.
	restarted := &Server{}
	require.Eventually(t, func() bool {
		status, err := restarted.batchTransactionStatus(context.Background(), "pending-graph")
		return err == nil && status.GraphStatus == "fresh" && status.Results[0].Reindexed && status.Results[0].ReindexAppliedGeneration == 8
	}, time.Second, time.Millisecond)
	if scheduled.Load() != 1 {
		t.Fatalf("status retry admitted %d watcher generations, want 1", scheduled.Load())
	}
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

func TestAtomicBatchDurableRecovery(t *testing.T) {
	t.Run("all-after-finishes-commit", func(t *testing.T) {
		var scheduled atomic.Int64
		s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
		dir := t.TempDir()
		paths := []string{
			writeAtomicBatchFixture(t, dir, "a.txt", "a0\n"),
			writeAtomicBatchFixture(t, dir, "b.txt", "b0\n"),
		}
		prepareAtomicRecoveryFixture(t, s, "recover-after", paths, []string{"a0\n", "b0\n"}, []string{"a1\n", "b1\n"})
		for i, path := range paths {
			if err := agents.AtomicWriteFile(path, []byte(fmt.Sprintf("%c1\n", 'a'+i)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		restarted := &Server{watcher: mutationTestWatcher{scheduled: &scheduled}, session: newSessionState(), mutationReindexWait: 100 * time.Millisecond}
		receipt, err := restarted.runBatchTransaction(context.Background(), []batchEditItem{atomicFileEdit(paths[0], "a0\n", "a1\n"), atomicFileEdit(paths[1], "b0\n", "b1\n")}, "recover-after")
		if err != nil {
			t.Fatal(err)
		}
		if !receipt.Recovered || receipt.Status != "committed" || receipt.DiskStatus != "committed" || receipt.GraphStatus != "fresh" {
			t.Fatalf("recovered receipt = %+v", receipt)
		}
		if scheduled.Load() != 2 {
			t.Fatalf("scheduled = %d", scheduled.Load())
		}
	})

	t.Run("mixed-commit-rolls-back", func(t *testing.T) {
		var scheduled atomic.Int64
		s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
		dir := t.TempDir()
		paths := []string{
			writeAtomicBatchFixture(t, dir, "a.txt", "a0\n"),
			writeAtomicBatchFixture(t, dir, "b.txt", "b0\n"),
		}
		prepareAtomicRecoveryFixture(t, s, "recover-mixed", paths, []string{"a0\n", "b0\n"}, []string{"a1\n", "b1\n"})
		if err := agents.AtomicWriteFile(paths[0], []byte("a1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		restarted := &Server{watcher: mutationTestWatcher{scheduled: &scheduled}, session: newSessionState()}
		status, err := restarted.batchTransactionStatus(context.Background(), "recover-mixed")
		if err != nil || status.Status != "prepared" || status.DiskStatus != "unknown" {
			t.Fatalf("read-only lookup of interrupted transaction = %+v, %v", status, err)
		}
		if got := readAtomicBatchFixture(t, paths[0]); got != "a1\n" {
			t.Fatalf("status rolled back the transaction: %q", got)
		}
		receipt, err := restarted.runBatchTransaction(context.Background(), []batchEditItem{atomicFileEdit(paths[0], "a0\n", "a1\n"), atomicFileEdit(paths[1], "b0\n", "b1\n")}, "recover-mixed")
		if err != nil {
			t.Fatal(err)
		}
		if !receipt.Recovered || receipt.Status != "aborted" || receipt.DiskStatus != "rolled_back" || receipt.GraphStatus != "not_started" {
			t.Fatalf("recovered receipt = %+v", receipt)
		}
		if readAtomicBatchFixture(t, paths[0]) != "a0\n" || readAtomicBatchFixture(t, paths[1]) != "b0\n" {
			t.Fatal("mixed recovery did not restore every original file")
		}
		if scheduled.Load() != 0 {
			t.Fatalf("rolled-back recovery scheduled %d reindexes", scheduled.Load())
		}
	})

	t.Run("unknown-disk-state-fails-closed", func(t *testing.T) {
		s := newAtomicBatchTestServer(t, mutationTestWatcher{})
		path := writeAtomicBatchFixture(t, t.TempDir(), "unknown.txt", "old\n")
		prepareAtomicRecoveryFixture(t, s, "recover-conflict", []string{path}, []string{"old\n"}, []string{"new\n"})
		if err := agents.AtomicWriteFile(path, []byte("external\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		restarted := &Server{watcher: mutationTestWatcher{}, session: newSessionState()}
		receipt, err := restarted.runBatchTransaction(context.Background(), []batchEditItem{atomicFileEdit(path, "old\n", "new\n")}, "recover-conflict")
		if err != nil {
			t.Fatal(err)
		}
		if receipt.Status != "recovery_conflict" || receipt.DiskStatus != "conflict" || !strings.Contains(receipt.Error, "unknown disk state") {
			t.Fatalf("conflict receipt = %+v", receipt)
		}
		if readAtomicBatchFixture(t, path) != "external\n" {
			t.Fatal("conflict recovery overwrote external bytes")
		}
	})
}
