//go:build !gortex_mcp_sharded || gortex_mcp_shard1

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
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
)

func durabilityEventIndex(events []string, prefix string, after int) int {
	for i := after + 1; i < len(events); i++ {
		if strings.HasPrefix(events[i], prefix) {
			return i
		}
	}
	return -1
}

func TestAtomicBatchDurabilityOrderAndDirectoryDeduplication(t *testing.T) {
	var scheduled atomic.Int64
	s := newAtomicBatchTestServer(t, mutationTestWatcher{scheduled: &scheduled})
	s.editAckMode = config.EditAckFull
	targetDir := t.TempDir()
	paths := []string{
		writeAtomicBatchFixture(t, targetDir, "a.txt", "a0\n"),
		writeAtomicBatchFixture(t, targetDir, "b.txt", "b0\n"),
	}
	transactionID := "durability-order"
	transactionDir := batchTransactionDir(transactionID)
	transactionRoot := filepath.Dir(transactionDir)
	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(event string) {
		eventsMu.Lock()
		events = append(events, event)
		eventsMu.Unlock()
	}
	// The committed batch can still be settling and cleaning up its journal in
	// the background after runBatchTransaction returns.
	s.batchDurabilityOverride = &batchDurabilityOps{
		writeFile: func(path string, content []byte, mode os.FileMode) error {
			base := filepath.Base(path)
			switch {
			case base == "manifest.json":
				var receipt batchTransactionReceipt
				if err := json.Unmarshal(content, &receipt); err != nil {
					t.Fatalf("decode manifest event: %v", err)
				}
				recordEvent(fmt.Sprintf("manifest:%s:%s", receipt.Status, receipt.GraphStatus))
			case strings.HasPrefix(base, "before-"):
				recordEvent("backup:" + base)
			default:
				recordEvent("target:" + base)
			}
			return durableAtomicWriteFile(path, content, mode)
		},
		syncDirectory: func(path string) error {
			switch filepath.Clean(path) {
			case filepath.Clean(targetDir):
				recordEvent("sync:target")
			case filepath.Clean(transactionDir):
				recordEvent("sync:journal")
			case filepath.Clean(transactionRoot):
				recordEvent("sync:journal-root")
			default:
				recordEvent("sync:" + filepath.Clean(path))
			}
			return syncBatchDirectory(path)
		},
		removeFile: func(path string) error {
			recordEvent("remove:" + filepath.Base(path))
			return os.Remove(path)
		},
	}

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(paths[0], "a0", "a1"),
		atomicFileEdit(paths[1], "b0", "b1"),
	}, transactionID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" || receipt.DiskStatus != "committed" || receipt.GraphStatus != "fresh" {
		t.Fatalf("receipt = %+v", receipt)
	}

	s.DrainBackground()
	eventsMu.Lock()
	snapshot := append([]string(nil), events...)
	eventsMu.Unlock()
	backupA := durabilityEventIndex(snapshot, "backup:before-0000.bin", -1)
	backupB := durabilityEventIndex(snapshot, "backup:before-0001.bin", backupA)
	prepared := durabilityEventIndex(snapshot, "manifest:prepared:", backupB)
	preparedSync := durabilityEventIndex(snapshot, "sync:journal", prepared)
	firstTarget := durabilityEventIndex(snapshot, "target:", preparedSync)
	secondTarget := durabilityEventIndex(snapshot, "target:", firstTarget)
	targetSync := durabilityEventIndex(snapshot, "sync:target", secondTarget)
	committed := durabilityEventIndex(snapshot, "manifest:committed:pending", targetSync)
	finalManifest := durabilityEventIndex(snapshot, "manifest:committed:fresh", committed)
	finalManifestSync := durabilityEventIndex(snapshot, "sync:journal", finalManifest)
	firstRemove := durabilityEventIndex(snapshot, "remove:", finalManifestSync)
	if backupA < 0 || backupB < 0 || prepared < 0 || preparedSync < 0 || firstTarget < 0 || secondTarget < 0 || targetSync < 0 || committed < 0 || finalManifest < 0 || finalManifestSync < 0 || firstRemove < 0 {
		t.Fatalf("durability events are out of order: %v", snapshot)
	}
	var targetSyncs int
	for _, event := range snapshot {
		if event == "sync:target" {
			targetSyncs++
		}
	}
	if targetSyncs != 1 {
		t.Fatalf("target directory synced %d times for two same-directory edits; events=%v", targetSyncs, snapshot)
	}
}

func TestAtomicBatchPreparedJournalSyncFailureWritesNoTargets(t *testing.T) {
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	path := writeAtomicBatchFixture(t, t.TempDir(), "target.txt", "old\n")
	transactionID := "prepared-sync-failure"
	transactionDir := filepath.Clean(batchTransactionDir(transactionID))
	var targetWrites atomic.Int64
	s.batchWriteOverride = func(string, []byte, os.FileMode) error {
		targetWrites.Add(1)
		return nil
	}
	s.batchDurabilityOverride = &batchDurabilityOps{
		syncDirectory: func(path string) error {
			if filepath.Clean(path) == transactionDir {
				return errors.New("injected journal fsync failure")
			}
			return syncBatchDirectory(path)
		},
	}

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(path, "old", "new"),
	}, transactionID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "aborted" || receipt.DiskStatus != "unchanged" || targetWrites.Load() != 0 {
		t.Fatalf("receipt=%+v target_writes=%d", receipt, targetWrites.Load())
	}
	if got := readAtomicBatchFixture(t, path); got != "old\n" {
		t.Fatalf("target changed before prepared journal became durable: %q", got)
	}
	if _, err := os.Stat(filepath.Join(transactionDir, "before-0000.bin")); err != nil {
		t.Fatalf("failed prepared journal discarded recovery backup: %v", err)
	}
}

func TestAtomicBatchTargetDirectorySyncFailureRollsBackDurably(t *testing.T) {
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	targetDir := t.TempDir()
	paths := []string{
		writeAtomicBatchFixture(t, targetDir, "a.txt", "a0\n"),
		writeAtomicBatchFixture(t, targetDir, "b.txt", "b0\n"),
	}
	var targetSyncCalls atomic.Int64
	s.batchDurabilityOverride = &batchDurabilityOps{
		syncDirectory: func(path string) error {
			if filepath.Clean(path) == filepath.Clean(targetDir) && targetSyncCalls.Add(1) == 1 {
				return errors.New("injected target directory fsync failure")
			}
			return syncBatchDirectory(path)
		},
	}

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(paths[0], "a0", "a1"),
		atomicFileEdit(paths[1], "b0", "b1"),
	}, "target-sync-failure")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "aborted" || receipt.DiskStatus != "rolled_back" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if targetSyncCalls.Load() != 2 {
		t.Fatalf("target directory sync calls = %d, want failed commit sync plus durable rollback sync", targetSyncCalls.Load())
	}
	if readAtomicBatchFixture(t, paths[0]) != "a0\n" || readAtomicBatchFixture(t, paths[1]) != "b0\n" {
		t.Fatal("directory fsync failure did not restore original files")
	}
}

func TestAtomicBatchTerminalManifestFailureRetainsRecoveryBackups(t *testing.T) {
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	path := writeAtomicBatchFixture(t, t.TempDir(), "target.txt", "old\n")
	transactionID := "terminal-manifest-failure"
	s.batchDurabilityOverride = &batchDurabilityOps{
		writeFile: func(path string, content []byte, mode os.FileMode) error {
			if filepath.Base(path) == "manifest.json" {
				var receipt batchTransactionReceipt
				if err := json.Unmarshal(content, &receipt); err != nil {
					return err
				}
				if receipt.Status == "committed" {
					return errors.New("injected terminal manifest failure")
				}
			}
			return durableAtomicWriteFile(path, content, mode)
		},
	}

	receipt, err := s.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(path, "old", "new"),
	}, transactionID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "committed" || receipt.DiskStatus != "committed" || !strings.Contains(receipt.Error, "terminal journal update failed") {
		t.Fatalf("receipt = %+v", receipt)
	}
	if got := readAtomicBatchFixture(t, path); got != "new\n" {
		t.Fatalf("committed content = %q", got)
	}
	backupPath := filepath.Join(batchTransactionDir(transactionID), "before-0000.bin")
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("terminal manifest failure discarded recovery backup: %v", err)
	}
	persisted, found, err := readBatchManifest(transactionID)
	if err != nil || !found || persisted.Status != "prepared" {
		t.Fatalf("persisted recovery point = %+v, found=%v, err=%v", persisted, found, err)
	}
}

func TestAtomicBatchCommitJournalWarningSurvivesPublication(t *testing.T) {
	// Hold the graph ticket open so the reply is pending on every platform;
	// a pre-completed ticket races its own resolution under a local ACK.
	done := make(chan indexer.MutationResult, 1)
	s := newAtomicBatchTestServer(t, mutationTestWatcher{done: done})
	path := writeAtomicBatchFixture(t, t.TempDir(), "target.txt", "old\n")
	const id = "first-commit-manifest-fails"
	var injected atomic.Bool
	s.batchDurabilityOverride = &batchDurabilityOps{writeFile: func(path string, data []byte, mode os.FileMode) error {
		// Fail only the committed write, the first journal entry after the disk commit.
		if path == batchManifestPath(id) && strings.Contains(string(data), `"status": "committed"`) && injected.CompareAndSwap(false, true) {
			return errors.New("injected post-commit journal failure")
		}
		return durableAtomicWriteFile(path, data, mode)
	}}
	receipt, err := s.runBatchTransaction(t.Context(), []batchEditItem{atomicFileEdit(path, "old", "new")}, id)
	if err != nil {
		t.Fatal(err)
	}
	if !injected.Load() {
		t.Fatal("the committed journal write was never attempted")
	}
	const warning = "disk committed; terminal journal update failed: injected post-commit journal failure"
	if receipt.DiskStatus != "committed" || receipt.GraphStatus != "pending" || receipt.Error != warning {
		t.Fatalf("reply lost the post-commit warning: %+v", receipt)
	}
	done <- indexer.MutationResult{RequestedGeneration: 1, AppliedGeneration: 1, Reindexed: true}
	close(done)
	deadline := time.Now().Add(5 * time.Second)
	for {
		stored, found, err := readBatchManifest(id)
		if err == nil && found && stored.GraphStatus == "fresh" {
			if stored.Error != warning {
				t.Fatalf("final journal lost the warning: %+v", stored)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("final journal never settled: %+v, found=%v, err=%v", stored, found, err)
		}
		time.Sleep(time.Millisecond)
	}
	s.DrainBackground()
}

func TestAtomicBatchRecoveryConflictRetainsBackup(t *testing.T) {
	s := newAtomicBatchTestServer(t, mutationTestWatcher{})
	dir := t.TempDir()
	path := writeAtomicBatchFixture(t, dir, "target.txt", "old\n")
	written := writeAtomicBatchFixture(t, dir, "written.txt", "old\n")
	transactionID := "recovery-conflict-backup"
	prepareAtomicRecoveryFixture(t, s, transactionID, []string{path, written}, []string{"old\n", "old\n"}, []string{"new\n", "new\n"})
	for target, content := range map[string]string{path: "external\n", written: "new\n"} {
		if err := durableAtomicWriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	restarted := &Server{watcher: mutationTestWatcher{}, session: newSessionState()}
	receipt, err := restarted.runBatchTransaction(context.Background(), []batchEditItem{
		atomicFileEdit(path, "old\n", "new\n"), atomicFileEdit(written, "old\n", "new\n"),
	}, transactionID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "recovery_conflict" || receipt.DiskStatus != "conflict" ||
		receipt.Files[0].OnDisk != "unknown" || receipt.Results[0].Status != "skipped" ||
		receipt.Files[1].OnDisk != "new" || receipt.Results[1].Status != "applied" {
		t.Fatalf("receipt = %+v", receipt)
	}
	backupPath := filepath.Join(batchTransactionDir(transactionID), "before-0000.bin")
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("recovery conflict discarded backup needed for operator repair: %v", err)
	}
	if got := readAtomicBatchFixture(t, path); got != "external\n" {
		t.Fatalf("recovery conflict overwrote external content: %q", got)
	}
}

func TestBatchTransactionJournalPathConfinesCallerID(t *testing.T) {
	root := filepath.Join(t.TempDir(), "transactions")
	t.Setenv(batchTransactionDirEnv, root)
	dir := batchTransactionDir("../../outside/transaction")
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.Contains(filepath.Base(dir), string(filepath.Separator)) {
		t.Fatalf("transaction ID escaped journal root: root=%q dir=%q rel=%q", root, dir, rel)
	}
}
