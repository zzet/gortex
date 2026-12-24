//go:build windows

package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func openBatchTargetNoDelete(t *testing.T, path string) syscall.Handle {
	t.Helper()
	return openBatchFile(t, path, syscall.GENERIC_READ, syscall.FILE_SHARE_READ)
}

func openBatchFile(t *testing.T, path string, access, shareMode uint32) syscall.Handle {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("utf16 %s: %v", path, err)
	}
	h, err := syscall.CreateFile(p,
		access,
		shareMode,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0)
	if err != nil {
		t.Fatalf("CreateFile %s: %v", path, err)
	}
	return h
}

// TestDurableAtomicWriteFileRetriesPastLongSharingViolation pins the batch
// commit path. Unlike the ordinary editor writer, this used to call os.Rename
// directly, so every sharing violation aborted the whole transaction and forced
// rollback even when the holder released within a few hundred milliseconds.
func TestDurableAtomicWriteFileRetriesPastLongSharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target.txt")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := openBatchTargetNoDelete(t, path)
	var released sync.WaitGroup
	released.Add(1)
	go func() {
		defer released.Done()
		time.Sleep(350 * time.Millisecond)
		_ = syscall.CloseHandle(h)
	}()

	if err := durableAtomicWriteFile(path, []byte("new"), 0o644); err != nil {
		t.Fatalf("durableAtomicWriteFile should retry past a transient hold: %v", err)
	}
	released.Wait()
	if got, err := os.ReadFile(path); err != nil || string(got) != "new" {
		t.Fatalf("content after retry = %q, err=%v", got, err)
	}
}

// TestBatchDurabilityRemoveRetriesPastLongSharingViolation verifies that the
// transaction's default delete operation inherits the longer shared retry
// budget. This is the path used by batch delete and source removal during a
// failed move rollback.
func TestBatchDurabilityRemoveRetriesPastLongSharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "held.txt")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := openBatchTargetNoDelete(t, path)
	var released sync.WaitGroup
	released.Add(1)
	go func() {
		defer released.Done()
		time.Sleep(350 * time.Millisecond)
		_ = syscall.CloseHandle(h)
	}()

	if err := new(Server).batchDurability().removeFile(path); err != nil {
		t.Fatalf("batch remove should retry past a transient hold: %v", err)
	}
	released.Wait()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("held file survived batch remove: %v", err)
	}
}

// TestBatchJournalReadsRetryPastLongSharingViolation holds the journal the way
// a replace in progress does: with delete access, sharing everything. Go does
// not share deletion when it opens a file, so a plain read fails until the
// handle is closed. A status request reads the manifest and a rollback the
// backups; both must wait for the release instead of failing.
func TestBatchJournalReadsRetryPastLongSharingViolation(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, t.TempDir())
	receipt := batchTransactionReceipt{
		Version: batchTransactionVersion, TransactionID: "held-journal", Status: "prepared",
		Files: []batchTransactionFile{{RelativePath: "held.txt", Backup: "before-0000.bin", BeforeSHA256: digestBatchBytes([]byte("old"))}},
	}
	if err := new(Server).persistBatchManifest(receipt); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(batchTransactionDir(receipt.TransactionID), receipt.Files[0].Backup)
	if err := os.WriteFile(backup, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		read       func() (bool, error)
	}{
		{"manifest", batchManifestPath(receipt.TransactionID), func() (bool, error) {
			_, found, err := readBatchManifest(receipt.TransactionID)
			return found, err
		}},
		{"backup", backup, func() (bool, error) {
			content, err := readBatchBackup(receipt, receipt.Files[0])
			return string(content) == "old", err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := openBatchFile(t, tc.path, windows.DELETE,
				syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE)
			release := sync.OnceFunc(func() { _ = syscall.CloseHandle(h) })
			t.Cleanup(release)
			if _, err := os.ReadFile(tc.path); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
				t.Fatalf("a plain read of the held file = %v, want a sharing violation", err)
			}
			time.AfterFunc(350*time.Millisecond, release)
			if ok, err := tc.read(); err != nil || !ok {
				t.Fatalf("read past a transient hold: ok=%v, err=%v", ok, err)
			}
		})
	}
}
