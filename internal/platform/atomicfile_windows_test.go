//go:build windows

package platform

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func openExclusiveNoDelete(t *testing.T, path string) syscall.Handle {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("utf16 %s: %v", path, err)
	}
	h, err := syscall.CreateFile(p,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0)
	if err != nil {
		t.Fatalf("CreateFile %s: %v", path, err)
	}
	return h
}

// TestRemoveFileRetriesPastLongSharingViolation pins the delete half of the
// shared policy. Batch delete/move used os.Remove directly, so a reader that
// held the destination for longer than the old 60ms platform retry failed the
// whole transaction even though the handle was released shortly afterwards.
func TestRemoveFileRetriesPastLongSharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "held.txt")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	h := openExclusiveNoDelete(t, path)
	var released sync.WaitGroup
	released.Add(1)
	go func() {
		defer released.Done()
		time.Sleep(350 * time.Millisecond)
		_ = syscall.CloseHandle(h)
	}()

	if err := RemoveFile(path); err != nil {
		t.Fatalf("RemoveFile should retry past a transient hold: %v", err)
	}
	released.Wait()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("held file survived RemoveFile: %v", err)
	}
}

func TestTransientSharingErrorIncludesMappedFile(t *testing.T) {
	for _, code := range []syscall.Errno{
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_USER_MAPPED_FILE,
	} {
		err := &os.PathError{Op: "rename", Path: "held.txt", Err: code}
		if got := classifyTransientFileError(err); got != transientFileErrorSharing {
			t.Fatalf("code %d classified as %v, want sharing", code, got)
		}
		if !transientSharingError(err) {
			t.Fatalf("code %d should be retried", code)
		}
	}
	accessErr := &os.PathError{Op: "rename", Path: "held.txt", Err: windows.ERROR_ACCESS_DENIED}
	if got := classifyTransientFileError(accessErr); got != transientFileErrorAccessDenied {
		t.Fatalf("ERROR_ACCESS_DENIED classified as %v, want access denied", got)
	}
	if !transientSharingError(accessErr) {
		t.Fatal("ERROR_ACCESS_DENIED should be retried")
	}
	notFoundErr := &os.PathError{Op: "rename", Path: "missing.txt", Err: windows.ERROR_FILE_NOT_FOUND}
	if transientSharingError(notFoundErr) {
		t.Fatal("ERROR_FILE_NOT_FOUND should not be retried")
	}
}

const holdFileHelperEnv = "GORTEX_TEST_HOLD_SHARING_FILE"

func TestHelperHoldFileForSharingViolation(t *testing.T) {
	path := os.Getenv(holdFileHelperEnv)
	if path == "" {
		return
	}
	h := openExclusiveNoDelete(t, path)
	defer func() { _ = syscall.CloseHandle(h) }()
	fmt.Fprintln(os.Stdout, "ready")
	buf := make([]byte, 1)
	_, _ = os.Stdin.Read(buf)
}

func TestReplaceFileBlockedByAnotherProcessNamesSharingViolation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	dst := filepath.Join(dir, "dst.txt")
	if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldFileForSharingViolation$")
	cmd.Env = append(os.Environ(), holdFileHelperEnv+"="+dst)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("helper failed to acquire handle: line=%q err=%v", line, err)
	}

	err = ReplaceFile(src, dst)
	if err == nil {
		t.Fatal("ReplaceFile succeeded while another process held an exclusive handle")
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		if errors.Is(err, ErrSharingViolation) {
			t.Fatalf("ERROR_ACCESS_DENIED must not wrap ErrSharingViolation: %v", err)
		}
		if !strings.Contains(err.Error(), "access denied after retrying") {
			t.Fatalf("expected access denied retry message, got %q", err.Error())
		}
	} else {
		if !errors.Is(err, ErrSharingViolation) {
			t.Fatalf("expected ErrSharingViolation, got %v", err)
		}
		if !strings.Contains(err.Error(), "another handle") {
			t.Fatalf("error must name another handle, got %q", err.Error())
		}
	}
	if got, readErr := os.ReadFile(dst); readErr != nil || string(got) != "old" {
		t.Fatalf("destination corrupted after failed replace: %q (err=%v)", got, readErr)
	}
}
