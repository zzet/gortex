//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/config"
)

const emptyFileSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func requireAbsentPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists or could not be inspected: %v", path, err)
	}
}

// isBatchFixture reports whether a write hook was called for a fixture. Hooks
// get the write target, whose directory is resolved: a short Windows name or a
// symlinked temp directory is spelled out there, but not in the fixture path.
func isBatchFixture(t *testing.T, target, fixture string) bool {
	t.Helper()
	if filepath.Base(target) != filepath.Base(fixture) {
		return false
	}
	targetDir, err := os.Stat(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	fixtureDir, err := os.Stat(filepath.Dir(fixture))
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(targetDir, fixtureDir)
}

func batchReceiptFile(t *testing.T, receipt batchTransactionReceipt, path string) batchTransactionFile {
	t.Helper()
	for _, file := range receipt.Files {
		if file.Path == path {
			return file
		}
	}
	t.Fatalf("receipt has no file record for %s: %+v", path, receipt.Files)
	return batchTransactionFile{}
}

func TestAtomicBatchCreatesFilesBesideOtherOperations(t *testing.T) {
	var scheduled atomic.Int64
	s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
	s.editAckMode = config.EditAckFull
	dir := t.TempDir()
	edited := writeAtomicBatchFixture(t, dir, "edited.txt", "before\n")
	source := writeAtomicBatchFixture(t, dir, "source.txt", "move me\n")
	destination := filepath.Join(dir, "destination.txt")
	deleted := writeAtomicBatchFixture(t, dir, "deleted.txt", "delete me\n")
	created := filepath.Join(dir, "new", "nested", "created.txt")
	empty := filepath.Join(dir, "empty.txt")

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileCreate(created, "created\n"),
		atomicFileCreate(empty, ""),
		atomicFileMove(source, destination, ""),
		atomicFileDelete(deleted, ""),
		atomicFileEdit(edited, "before", "after"),
	}, "file-create-success")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" || receipt.DiskStatus != "committed" || receipt.GraphStatus != "fresh" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if receipt.Summary["applied"] != 5 {
		t.Fatalf("summary = %v", receipt.Summary)
	}
	for path, want := range map[string]string{created: "created\n", empty: "", destination: "move me\n", edited: "after\n"} {
		if got := readAtomicBatchFixture(t, path); got != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	requireAbsentPath(t, source)
	requireAbsentPath(t, deleted)
	if scheduled.Load() != 6 {
		t.Fatalf("scheduled = %d, want every touched path", scheduled.Load())
	}

	// The receipt tells a file that was absent from one that was empty: the
	// before state has no digest, and the after state always has one.
	for path, digest := range map[string]string{created: testSHA256("created\n"), empty: emptyFileSHA256} {
		file := batchReceiptFile(t, receipt, path)
		if !file.BeforeAbsent || file.AfterAbsent || file.BeforeSHA256 != "" || file.Backup != "" {
			t.Fatalf("%s before state = %+v", path, file)
		}
		if file.AfterSHA256 != digest || file.Mode != 0o644 {
			t.Fatalf("%s after state = %+v", path, file)
		}
	}
	for _, result := range receipt.Results {
		if result.Op != "create_file" {
			continue
		}
		if result.Status != "applied" || !result.Reindexed || result.FilePath == "" || result.DestinationPath != "" {
			t.Fatalf("create result = %+v", result)
		}
	}
	if os.PathSeparator != '\\' {
		info, err := os.Stat(created)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("created mode = %v", info.Mode())
		}
	}
}

func TestAtomicBatchCreateIdempotentRetry(t *testing.T) {
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	created := filepath.Join(t.TempDir(), "created.txt")
	edits := []batchEditItem{atomicFileCreate(created, "")}
	var writes atomic.Int64
	s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		writes.Add(1)
		return agents.AtomicWriteFile(path, content, mode)
	}

	first, err := s.runBatchTransaction(context.Background(), edits, "file-create-idempotent")
	if err != nil {
		t.Fatal(err)
	}
	// The path exists now, so running the create again would be refused. The
	// replay has to answer with the first commit instead.
	second, err := s.runBatchTransaction(context.Background(), edits, "file-create-idempotent")
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != "committed" || second.Status != "committed" || writes.Load() != 1 {
		t.Fatalf("first=%+v second=%+v writes=%d", first, second, writes.Load())
	}

	// Different content is a different payload, and so is a missing one.
	for _, other := range []batchEditItem{atomicFileCreate(created, "other\n"), {Op: "create_file", Path: created}} {
		if _, err := s.runBatchTransaction(context.Background(), []batchEditItem{other}, "file-create-idempotent"); err == nil ||
			!strings.Contains(err.Error(), "different edit payload") {
			t.Fatalf("reused transaction_id error = %v", err)
		}
	}
}

func TestAtomicBatchCreateRollsBackWhenALaterStepFails(t *testing.T) {
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir := t.TempDir()
	created := filepath.Join(dir, "aaa-created.txt")
	empty := filepath.Join(dir, "bbb-empty.txt")
	edited := writeAtomicBatchFixture(t, dir, "edited.txt", "before\n")
	last := writeAtomicBatchFixture(t, dir, "last.txt", "before\n")
	var failed atomic.Bool
	s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		if isBatchFixture(t, path, last) {
			failed.Store(true)
			// Everything ahead of the failure has to be on disk already, or
			// this would not exercise the rollback of a create.
			if readAtomicBatchFixture(t, created) != "created\n" || readAtomicBatchFixture(t, empty) != "" {
				t.Error("creates were not written before the failing step")
			}
			return errors.New("injected write failure")
		}
		return agents.AtomicWriteFile(path, content, mode)
	}

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileCreate(created, "created\n"),
		atomicFileCreate(empty, ""),
		atomicFileEdit(edited, "before", "after"),
		atomicFileEdit(last, "before", "after"),
	}, "file-create-rollback")
	if err != nil {
		t.Fatal(err)
	}
	if !failed.Load() {
		t.Fatal("the last write was never attempted")
	}
	if receipt.Status != "aborted" || receipt.DiskStatus != "rolled_back" {
		t.Fatalf("receipt = %+v", receipt)
	}
	requireAbsentPath(t, created)
	requireAbsentPath(t, empty)
	if readAtomicBatchFixture(t, edited) != "before\n" || readAtomicBatchFixture(t, last) != "before\n" {
		t.Fatal("rollback did not restore the edited files")
	}
}

// A file that appears between the locked snapshot and the write belongs to
// someone else. The batch leaves it alone and still undoes its own changes, and
// the receipt tells the two apart.
func TestAtomicBatchKeepsAFileThatAppearsAndRestoresTheRest(t *testing.T) {
	for name, tc := range map[string]struct {
		racer string // what the other writer puts at the destination
		move  bool   // the destination is one of a move
	}{
		"create":                     {racer: "racer\n"},
		"create of the same content": {racer: "planned\n"},
		"create of an empty file":    {racer: ""},
		"destination of a move":      {racer: "racer\n", move: true},
		"move of the same content":   {racer: "planned\n", move: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAtomicBatchTestServer(t, mutationTestWatcher{})
			dir := t.TempDir()
			first := writeAtomicBatchFixture(t, dir, "aaa.txt", "before\n")
			taken := filepath.Join(dir, "taken.txt")
			edits := []batchEditItem{atomicFileEdit(first, "before", "after"), atomicFileCreate(taken, "planned\n")}
			if tc.move {
				source := writeAtomicBatchFixture(t, dir, "zzz.txt", "planned\n")
				edits[1] = batchEditItem{Op: "move_file", SourcePath: source, DestinationPath: taken}
			}
			var raced atomic.Bool
			s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
				if isBatchFixture(t, path, first) {
					raced.Store(true)
					writeAtomicBatchFixture(t, dir, "taken.txt", tc.racer)
				}
				return agents.AtomicWriteFile(path, content, mode)
			}

			receipt, err := s.runBatchTransaction(context.Background(), edits, "taken-destination")
			if err != nil {
				t.Fatal(err)
			}
			if !raced.Load() {
				t.Fatal("the other writer never ran")
			}
			if receipt.Status != "aborted" || receipt.DiskStatus != "rolled_back" || !strings.Contains(receipt.Error, errBatchDestinationExists.Error()) {
				t.Fatalf("receipt = %+v", receipt)
			}
			if got := readAtomicBatchFixture(t, first); got != "before\n" {
				t.Errorf("the earlier edit was not undone: %q", got)
			}
			if got := readAtomicBatchFixture(t, taken); got != tc.racer {
				t.Errorf("the other writer's file = %q, want %q", got, tc.racer)
			}
			if tc.move && readAtomicBatchFixture(t, filepath.Join(dir, "zzz.txt")) != "planned\n" {
				t.Error("the source of the move is gone")
			}
			if len(receipt.Files) != len(edits)+map[bool]int{true: 1}[tc.move] {
				t.Fatalf("files = %+v", receipt.Files)
			}
			for _, file := range receipt.Files {
				if file.DestinationTaken != (file.Path == taken) {
					t.Errorf("%s: destination_taken = %v", file.RelativePath, file.DestinationTaken)
				}
			}
			for i, want := range []string{"skipped", "failed"} {
				if receipt.Results[i].Status != want {
					t.Errorf("result %d = %+v, want %s", i, receipt.Results[i], want)
				}
			}

			// The same call after a lost reply gets the same answer.
			s.batchWriteOverride = nil
			replay, err := s.runBatchTransaction(context.Background(), edits, "taken-destination")
			if err != nil {
				t.Fatal(err)
			}
			if replay.Status != receipt.Status || replay.DiskStatus != receipt.DiskStatus || replay.Error != receipt.Error {
				t.Fatalf("replay = %+v", replay)
			}
			if readAtomicBatchFixture(t, first) != "before\n" || readAtomicBatchFixture(t, taken) != tc.racer {
				t.Fatal("the replay changed the files")
			}
		})
	}
}

// The path is still free when the batch looks at it, and the other writer wins
// the moment before the file is published. The publication itself has to refuse.
func TestAtomicBatchNeverReplacesAFileThatAppearsAtPublication(t *testing.T) {
	for name, tc := range map[string]struct {
		racer string
		move  bool
	}{
		"create":                     {racer: "racer\n"},
		"create of the same content": {racer: "planned\n"},
		"create of an empty file":    {racer: ""},
		"destination of a move":      {racer: "racer\n", move: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAtomicBatchTestServer(t, mutationTestWatcher{})
			dir := t.TempDir()
			first := writeAtomicBatchFixture(t, dir, "aaa.txt", "before\n")
			taken := filepath.Join(dir, "taken.txt")
			edits := []batchEditItem{
				atomicFileEdit(first, "before", "after"),
				atomicFileCreate(filepath.Join(dir, "bbb.txt"), "created\n"),
				atomicFileCreate(taken, "planned\n"),
			}
			if tc.move {
				source := writeAtomicBatchFixture(t, dir, "zzz.txt", "planned\n")
				edits[2] = batchEditItem{Op: "move_file", SourcePath: source, DestinationPath: taken}
			}
			var raced atomic.Bool
			var publishErr error
			s.batchDurabilityOverride = &batchDurabilityOps{createFile: func(path string, content []byte, mode os.FileMode) error {
				if filepath.Base(path) != "taken.txt" {
					return durableAtomicCreateFile(path, content, mode)
				}
				if got := readAtomicBatchFixture(t, first); got != "after\n" {
					t.Errorf("the earlier edit was not on disk yet: %q", got)
				}
				requireAbsentPath(t, taken)
				raced.Store(true)
				writeAtomicBatchFixture(t, dir, "taken.txt", tc.racer)
				publishErr = durableAtomicCreateFile(path, content, mode)
				return publishErr
			}}

			receipt, err := s.runBatchTransaction(context.Background(), edits, "taken-at-publication")
			if err != nil {
				t.Fatal(err)
			}
			if !raced.Load() || !errors.Is(publishErr, errBatchDestinationExists) {
				t.Fatalf("raced = %v, publication = %v", raced.Load(), publishErr)
			}
			if receipt.Status != "aborted" || receipt.DiskStatus != "rolled_back" || !strings.Contains(receipt.Error, errBatchDestinationExists.Error()) {
				t.Fatalf("receipt = %+v", receipt)
			}
			if got := readAtomicBatchFixture(t, taken); got != tc.racer {
				t.Errorf("the other writer's file = %q, want %q", got, tc.racer)
			}
			if got := readAtomicBatchFixture(t, first); got != "before\n" {
				t.Errorf("the earlier edit was not undone: %q", got)
			}
			requireAbsentPath(t, filepath.Join(dir, "bbb.txt"))
			if tc.move && readAtomicBatchFixture(t, filepath.Join(dir, "zzz.txt")) != "planned\n" {
				t.Error("the source of the move is gone")
			}
			for _, file := range receipt.Files {
				if want := filepath.Base(file.Path) == "taken.txt"; file.DestinationTaken != want {
					t.Errorf("%s: destination_taken = %v", file.RelativePath, file.DestinationTaken)
				}
			}
			if left, err := filepath.Glob(filepath.Join(dir, ".gortex-batch-*")); err != nil || len(left) != 0 {
				t.Errorf("temporary files left: %v, %v", left, err)
			}
		})
	}
}

// A restart in the middle of that rollback finishes it, because the journal
// says that the file at the destination is not the batch's own.
func TestAtomicBatchRestartFinishesTheRollbackAroundATakenDestination(t *testing.T) {
	const id = "taken-restart"
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir, saved := t.TempDir(), filepath.Join(t.TempDir(), "journal")
	first := writeAtomicBatchFixture(t, dir, "aaa.txt", "before\n")
	taken := filepath.Join(dir, "taken.txt")
	edits := []batchEditItem{atomicFileEdit(first, "before", "after"), atomicFileCreate(taken, "planned\n")}
	s.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		writeAtomicBatchFixture(t, dir, "taken.txt", "racer\n")
		return agents.AtomicWriteFile(path, content, mode)
	}
	// Keep the journal as it is right before the edit is restored.
	var restoring atomic.Bool
	s.batchDurabilityOverride = &batchDurabilityOps{writeFile: func(path string, content []byte, mode os.FileMode) error {
		if isBatchFixture(t, path, first) {
			restoring.Store(true)
			if err := os.CopyFS(saved, os.DirFS(batchTransactionDir(id))); err != nil {
				t.Error(err)
			}
		}
		return durableAtomicWriteFile(path, content, mode)
	}}
	if _, err := s.runBatchTransaction(context.Background(), edits, id); err != nil {
		t.Fatal(err)
	}

	if !restoring.Load() {
		t.Fatal("the edit was never restored")
	}

	// Go back to that moment, and restart there.
	if err := os.RemoveAll(batchTransactionDir(id)); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(batchTransactionDir(id), os.DirFS(saved)); err != nil {
		t.Fatal(err)
	}
	writeAtomicBatchFixture(t, dir, "aaa.txt", "after\n")
	restarted := &Server{watcher: mutationTestWatcher{}, session: newSessionState()}
	t.Cleanup(restarted.DrainBackground)
	receipt, err := restarted.runBatchTransaction(context.Background(), edits, id)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Recovered || receipt.Status != "aborted" || receipt.DiskStatus != "rolled_back" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if readAtomicBatchFixture(t, first) != "before\n" || readAtomicBatchFixture(t, taken) != "racer\n" {
		t.Fatal("the restart did not finish the rollback, or touched the other writer's file")
	}
}

func TestAtomicBatchCreateRecoveryAfterRestart(t *testing.T) {
	const beforeEdit, afterEdit = "before\n", "after\n"
	cases := []struct {
		name       string
		content    string
		onDisk     *string // the created path at restart; nil when absent
		edited     string  // the edited file at restart
		wantStatus string
		wantDisk   string
	}{
		{"nothing written", "created\n", nil, beforeEdit, "aborted", "unchanged"},
		{"create written, edit not", "created\n", ptrTo("created\n"), beforeEdit, "aborted", "rolled_back"},
		{"empty create written, edit not", "", ptrTo(""), beforeEdit, "aborted", "rolled_back"},
		{"edit written, create not", "created\n", nil, afterEdit, "aborted", "rolled_back"},
		{"edit written, empty create not", "", nil, afterEdit, "aborted", "rolled_back"},
		{"everything written", "created\n", ptrTo("created\n"), afterEdit, "committed", "committed"},
		{"everything written, empty create", "", ptrTo(""), afterEdit, "committed", "committed"},
		{"unknown content at the created path", "created\n", ptrTo("someone else\n"), beforeEdit, "recovery_conflict", "conflict"},
		{"empty file where content was planned", "created\n", ptrTo(""), beforeEdit, "recovery_conflict", "conflict"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			s := newAtomicBatchTestServer(t, mutationTestWatcher{})
			dir := t.TempDir()
			edited := writeAtomicBatchFixture(t, dir, "edited.txt", beforeEdit)
			created := filepath.Join(dir, "created.txt")
			edits := []batchEditItem{atomicFileCreate(created, testCase.content), atomicFileEdit(edited, "before", "after")}

			// Journal the batch through the real planner, then leave the disk
			// the way an interrupted commit would.
			ctx := context.Background()
			plans := s.planBatchTransaction(ctx, edits, true)
			buffers, paths, err := s.readBatchBuffers(ctx, plans, nil)
			if err != nil {
				t.Fatal(err)
			}
			results, _, err := applyBatchPlans(plans, buffers, nil)
			if err != nil {
				t.Fatal(err)
			}
			receipt := batchTransactionReceipt{
				Version: batchTransactionVersion, TransactionID: "recover-create", Fingerprint: batchEditFingerprint(edits),
				Status: "preparing", DiskStatus: "unchanged", GraphStatus: "not_started",
				Results: results, Summary: batchSummary(results),
			}
			if err := s.prepareBatchJournal(&receipt, buffers, paths); err != nil {
				t.Fatal(err)
			}
			writeAtomicBatchFixture(t, dir, "edited.txt", testCase.edited)
			if testCase.onDisk != nil {
				writeAtomicBatchFixture(t, dir, "created.txt", *testCase.onDisk)
			}

			restarted := &Server{watcher: mutationTestWatcher{}, session: newSessionState()}
			t.Cleanup(restarted.DrainBackground)
			recovered, err := restarted.runBatchTransaction(ctx, edits, "recover-create")
			if err != nil {
				t.Fatal(err)
			}
			if !recovered.Recovered || recovered.Status != testCase.wantStatus || recovered.DiskStatus != testCase.wantDisk {
				t.Fatalf("recovered receipt = %+v", recovered)
			}
			switch testCase.wantStatus {
			case "aborted":
				requireAbsentPath(t, created)
				if got := readAtomicBatchFixture(t, edited); got != beforeEdit {
					t.Fatalf("edited = %q", got)
				}
			case "committed":
				if readAtomicBatchFixture(t, created) != testCase.content || readAtomicBatchFixture(t, edited) != afterEdit {
					t.Fatal("recovery changed a finished commit")
				}
			case "recovery_conflict":
				if got := readAtomicBatchFixture(t, created); got != *testCase.onDisk {
					t.Fatalf("recovery touched a file it did not write: %q", got)
				}
			}
		})
	}
}

func ptrTo(value string) *string { return &value }

// TestBatchCreateRefusals runs every refused create through the dry run and the
// real run. Both must refuse in the same words and leave the tree as it was.
func TestBatchCreateRefusals(t *testing.T) {
	cases := []struct {
		name     string
		symlinks bool
		setup    func(t *testing.T, root string) []batchEditItem
		want     string
	}{
		{
			name: "path exists",
			setup: func(t *testing.T, root string) []batchEditItem {
				return []batchEditItem{atomicFileCreate(writeAtomicBatchFixture(t, root, "taken.txt", "taken\n"), "new\n")}
			},
			want: "destination already exists",
		},
		{
			name: "path exists with the same content",
			setup: func(t *testing.T, root string) []batchEditItem {
				return []batchEditItem{atomicFileCreate(writeAtomicBatchFixture(t, root, "taken.txt", "same\n"), "same\n")}
			},
			want: "destination already exists",
		},
		{
			name: "path is an empty file",
			setup: func(t *testing.T, root string) []batchEditItem {
				return []batchEditItem{atomicFileCreate(writeAtomicBatchFixture(t, root, "taken.txt", ""), "")}
			},
			want: "destination already exists",
		},
		{
			name: "path is a directory",
			setup: func(t *testing.T, root string) []batchEditItem {
				directory := filepath.Join(root, "directory")
				if err := os.Mkdir(directory, 0o755); err != nil {
					t.Fatal(err)
				}
				return []batchEditItem{atomicFileCreate(directory, "new\n")}
			},
			want: "destination already exists",
		},
		{
			name:     "path is a dangling symlink",
			symlinks: true,
			setup: func(t *testing.T, root string) []batchEditItem {
				link := filepath.Join(root, "link.txt")
				if err := os.Symlink(filepath.Join(root, "missing.txt"), link); err != nil {
					t.Fatal(err)
				}
				return []batchEditItem{atomicFileCreate(link, "new\n")}
			},
			want: "create_file path contains symlink component",
		},
		{
			name:     "parent is a symlink inside the repository",
			symlinks: true,
			setup: func(t *testing.T, root string) []batchEditItem {
				if err := os.Mkdir(filepath.Join(root, "real"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "linked")); err != nil {
					t.Fatal(err)
				}
				return []batchEditItem{atomicFileCreate(filepath.Join(root, "linked", "new.txt"), "new\n")}
			},
			want: "create_file path contains symlink component",
		},
		{
			name: "outside the repository",
			setup: func(t *testing.T, root string) []batchEditItem {
				return []batchEditItem{atomicFileCreate(filepath.Join(filepath.Dir(root), "outside.txt"), "new\n")}
			},
			want: "outside",
		},
		{
			name:     "parent symlink leaves the repository",
			symlinks: true,
			setup: func(t *testing.T, root string) []batchEditItem {
				if err := os.Symlink(t.TempDir(), filepath.Join(root, "escape")); err != nil {
					t.Fatal(err)
				}
				return []batchEditItem{atomicFileCreate(filepath.Join(root, "escape", "new.txt"), "new\n")}
			},
			want: "outside",
		},
		{
			name: "git metadata",
			setup: func(t *testing.T, root string) []batchEditItem {
				return []batchEditItem{atomicFileCreate(filepath.Join(root, ".git", "hooks", "pre-commit"), "new\n")}
			},
			want: ".git",
		},
		{
			name: "created twice",
			setup: func(t *testing.T, root string) []batchEditItem {
				path := filepath.Join(root, "new.txt")
				return []batchEditItem{atomicFileCreate(path, "first\n"), atomicFileCreate(path, "second\n")}
			},
			want: "file lifecycle operation overlaps batch item 1",
		},
		{
			name: "created and edited",
			setup: func(t *testing.T, root string) []batchEditItem {
				path := filepath.Join(root, "new.txt")
				return []batchEditItem{atomicFileCreate(path, "first\n"), atomicFileEdit(path, "first", "second")}
			},
			want: "file lifecycle operation overlaps batch item 1",
		},
		{
			name: "created where a deleted file was",
			setup: func(t *testing.T, root string) []batchEditItem {
				path := writeAtomicBatchFixture(t, root, "old.txt", "old\n")
				return []batchEditItem{atomicFileDelete(path, ""), atomicFileCreate(path, "new\n")}
			},
			want: "file lifecycle operation overlaps batch item 1",
		},
		{
			name: "created where a move lands",
			setup: func(t *testing.T, root string) []batchEditItem {
				source := writeAtomicBatchFixture(t, root, "source.txt", "source\n")
				path := filepath.Join(root, "new.txt")
				return []batchEditItem{atomicFileMove(source, path, ""), atomicFileCreate(path, "new\n")}
			},
			want: "file lifecycle operation overlaps batch item",
		},
		{
			name: "names that differ only by case",
			setup: func(t *testing.T, root string) []batchEditItem {
				return []batchEditItem{
					atomicFileCreate(filepath.Join(root, "new", "File.txt"), "first\n"),
					atomicFileCreate(filepath.Join(root, "new", "file.txt"), "second\n"),
				}
			},
			want: "differ only by case",
		},
		{
			name: "a created file is another item's directory",
			setup: func(t *testing.T, root string) []batchEditItem {
				return []batchEditItem{
					atomicFileCreate(filepath.Join(root, "new"), "file\n"),
					atomicFileCreate(filepath.Join(root, "new", "child.txt"), "child\n"),
				}
			},
			want: "create_file path is a parent directory of the path batch item 2 creates",
		},
		{
			name: "a moved file is a created file's directory",
			setup: func(t *testing.T, root string) []batchEditItem {
				source := writeAtomicBatchFixture(t, root, "source.txt", "source\n")
				return []batchEditItem{
					atomicFileMove(source, filepath.Join(root, "new"), ""),
					atomicFileCreate(filepath.Join(root, "new", "child.txt"), "child\n"),
				}
			},
			want: "move destination is a parent directory of the path batch item 2 creates",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.symlinks && os.PathSeparator == '\\' {
				t.Skip("symlink creation is not reliably available on Windows CI")
			}
			root := filepath.Join(t.TempDir(), "repo")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			transactions := filepath.Join(t.TempDir(), "transactions")
			t.Setenv(batchTransactionDirEnv, transactions)
			s := newReadGuardServer(t, root)
			edits := testCase.setup(t, root)
			before := snapshotTree(t, filepath.Dir(root))

			args := make([]any, 0, len(edits))
			for _, edit := range edits {
				args = append(args, lifecycleDryRunArgs(edit))
			}
			_, plan := dryRunPlan(t, s, args)
			var refusals []string
			for _, entry := range plan {
				if kind, refusal, refused := strings.Cut(planStatus(t, entry), ": "); refused && (kind == "conflict" || kind == "failed") {
					refusals = append(refusals, refusal)
				}
			}
			if len(refusals) == 0 {
				t.Fatalf("dry run planned a refused create: %v", plan)
			}
			requireNoTransactionState(t, transactions)

			receipt, err := s.runBatchTransaction(context.Background(), edits, "file-create-refused")
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Status != "aborted" || receipt.DiskStatus != "unchanged" || !strings.Contains(receipt.Error, testCase.want) {
				t.Fatalf("receipt = %+v, want a refusal containing %q", receipt, testCase.want)
			}
			if refusals[0] != receipt.Error {
				t.Fatalf("dry run refused with %q, the real run with %q", refusals[0], receipt.Error)
			}
			if after := snapshotTree(t, filepath.Dir(root)); !reflect.DeepEqual(before, after) {
				t.Fatalf("refused create changed disk: before=%v after=%v", before, after)
			}
		})
	}
}

func TestBatchCreateDryRunReportsThePlannedFile(t *testing.T) {
	root := t.TempDir()
	transactions := filepath.Join(t.TempDir(), "transactions")
	t.Setenv(batchTransactionDirEnv, transactions)
	s := newReadGuardServer(t, root)
	before := snapshotTree(t, root)

	resp, plan := dryRunPlan(t, s, []any{
		lifecycleDryRunArgs(atomicFileCreate(filepath.Join(root, "new", "a.txt"), "created\n")),
		lifecycleDryRunArgs(atomicFileCreate(filepath.Join(root, "new", "b.txt"), "")),
	})
	if len(plan) != 2 || resp["conflicts"] != float64(0) {
		t.Fatalf("response = %v", resp)
	}
	for i, want := range []struct {
		path  string
		bytes float64
	}{{"new/a.txt", 8}, {"new/b.txt", 0}} {
		entry := plan[i]
		if planStatus(t, entry) != "planned" || entry["op"] != "create_file" || entry["path"] != want.path {
			t.Fatalf("entry = %v", entry)
		}
		if entry["resolved_path"] != filepath.Join(root, filepath.FromSlash(want.path)) || entry["content_bytes"] != want.bytes {
			t.Fatalf("entry = %v", entry)
		}
		if state := planState(t, entry, "destination_state"); state["exists"] != false || state["kind"] != "absent" {
			t.Fatalf("destination state = %v", state)
		}
		if _, present := entry["source_state"]; present {
			t.Fatalf("a create has no source: %v", entry)
		}
	}
	if after := snapshotTree(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("dry run changed disk: before=%v after=%v", before, after)
	}
	requireNoTransactionState(t, transactions)
}

func TestParseBatchEditsCreateFile(t *testing.T) {
	items, err := parseBatchEdits(`[{"op":"create_file","path":"new.txt","content":"text"},{"op":"create_file","path":"empty.txt","content":""}]`)
	if err != nil {
		t.Fatal(err)
	}
	if items[0].Content == nil || *items[0].Content != "text" || items[1].Content == nil || *items[1].Content != "" {
		t.Fatalf("items = %+v", items)
	}

	for payload, want := range map[string]string{
		`[{"op":"create_file","path":"new.txt"}]`:                                       "missing: content",
		`[{"op":"create_file","content":"text"}]`:                                       "missing: path",
		`[{"op":"create_file","path":"new.txt","content":null}]`:                        "content must be a string",
		`[{"op":"create_file","path":"new.txt","content":7}]`:                           "invalid item fields",
		`[{"path":"new.txt","content":"text"}]`:                                         "create_file requires an explicit op",
		`[{"op":"create_file","path":"new.txt","content":"text","new_string":"x"}]`:     "mixes fields",
		`[{"op":"create_file","path":"new.txt","content":"text","expected_sha256":""}]`: "mixes fields",
	} {
		if _, err := parseBatchEdits(payload); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", payload, err, want)
		}
	}
}

// Adding a field must not change what an older payload is matched by: a replay
// after an upgrade is found through the fingerprint in its journal.
func TestBatchCreateKeepsOlderFingerprints(t *testing.T) {
	items, err := parseBatchEdits(`[{"op":"edit_file","path":"a.txt","old_string":"a","new_string":"b","content":"ignored"},{"op":"delete_file","path":"b.txt"}]`)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"op":"edit_file","path":"a.txt","old_string":"a","new_string":"b"},{"op":"delete_file","path":"b.txt"}]`
	if string(payload) != want {
		t.Fatalf("payload = %s, want %s", payload, want)
	}
}

// TestAtomicBatchCreateRefreshesRealGraph creates a file through the tool and
// the real indexer, then looks its symbol up.
func TestAtomicBatchCreateRefreshesRealGraph(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	srv, dir := setupTestServer(t)
	srv.editAckMode = config.EditAckFull
	t.Cleanup(srv.DrainBackground)

	res := callBatchEdit(t, srv, map[string]any{"edits": []any{map[string]any{
		"op": "create_file", "path": filepath.Join(dir, "added", "added.go"),
		"content": "package added\n\nfunc addedFn() {}\n",
	}}})
	if res.IsError {
		t.Fatalf("batch failed: %s", readText(t, res))
	}
	var receipt batchTransactionReceipt
	if err := json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" || receipt.GraphStatus != "fresh" || len(receipt.Results) != 1 || !receipt.Results[0].Reindexed {
		t.Fatalf("receipt = %+v", receipt)
	}
	if receipt.Results[0].FilePath != "added/added.go" {
		t.Fatalf("result path = %q", receipt.Results[0].FilePath)
	}
	if srv.engineFor(context.Background()).GetSymbol("added/added.go::addedFn") == nil {
		t.Fatal("the graph does not resolve the created file's symbol")
	}
}

func TestBatchCreateParseGate(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	srv, dir := setupTestServer(t)
	t.Cleanup(srv.DrainBackground)
	path := filepath.Join(dir, "broken.go")
	edit := map[string]any{"op": "create_file", "path": path, "content": "package main\n\nfunc broken( {\n"}

	res := callBatchEdit(t, srv, map[string]any{"edits": []any{edit}, "transaction_id": "gated"})
	var receipt batchTransactionReceipt
	if err := json.Unmarshal([]byte(readText(t, res)), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "aborted" || !strings.Contains(receipt.Error, "parse") {
		t.Fatalf("receipt = %+v", receipt)
	}
	requireAbsentPath(t, path)

	res = callBatchEdit(t, srv, map[string]any{"edits": []any{edit}, "transaction_id": "allowed", "allow_parse_errors": true})
	if err := json.Unmarshal([]byte(readText(t, res)), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" {
		t.Fatalf("receipt = %+v", receipt)
	}
}
