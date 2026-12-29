package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplaceFileReplacesAnExistingDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceFile(src, dst); err != nil {
		t.Fatalf("ReplaceFile: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" {
		t.Fatalf("destination = %q, want %q", got, "new")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source survived the replace: %v", err)
	}
	if err := ReplaceFile(src, dst); err == nil {
		t.Fatal("replacing from a missing source succeeded")
	}
}

func TestWriteFileAtomicReplacesContentAndMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	for _, step := range []struct {
		data string
		perm os.FileMode
	}{{"first", 0o644}, {"second", 0o600}} {
		if err := WriteFileAtomic(path, []byte(step.data), step.perm); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != step.data {
			t.Fatalf("content = %q, %v, want %q", got, err, step.data)
		}
		// Windows has no permission bits beyond read-only.
		if runtime.GOOS == "windows" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != step.perm {
			t.Fatalf("mode = %v, %v, want %v", info.Mode().Perm(), err, step.perm)
		}
	}
	requireOnlyEntry(t, dir, "config.yaml")
}

func TestWriteFileAtomicLeavesNothingBehindWhenItFails(t *testing.T) {
	dir := t.TempDir()
	// A file cannot be moved over a directory.
	path := filepath.Join(dir, "config.yaml")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("data"), 0o600); err == nil {
		t.Fatal("expected an error")
	}
	requireOnlyEntry(t, dir, "config.yaml")
}

// requireOnlyEntry fails if dir holds anything besides name, such as a
// temporary file that was left behind.
func requireOnlyEntry(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != name {
		t.Fatalf("entries of %s = %v, want only %s", dir, entries, name)
	}
}

func TestReadFileReturnsContentAndReportsAMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := ReadFile(path); err != nil || string(data) != "content" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	if _, err := ReadFile(path + ".missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFile of a missing file = %v, want os.ErrNotExist", err)
	}
}

// TestReplaceFileSurvivesConcurrentReplacers commits the same destination from
// many goroutines at once. On Windows a replace whose destination another
// goroutine is replacing or reading fails with a sharing violation, so every
// caller has to get its write in.
func TestReplaceFileSurvivesConcurrentReplacers(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src, err := os.CreateTemp(dir, "src-*")
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := src.Write([]byte{byte('a' + i)}); err != nil {
				t.Error(err)
				return
			}
			if err := src.Close(); err != nil {
				t.Error(err)
				return
			}
			if err := ReplaceFile(src.Name(), dst); err != nil {
				t.Errorf("ReplaceFile: %v", err)
			}
		}()
	}
	wg.Wait()

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("destination = %q, want one committed write", got)
	}
}

func TestClaimFileHasSingleWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claimed")
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ClaimFile(path) {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("claim winners = %d, want 1", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("claimed file survived: %v", err)
	}
	if ClaimFile(path) {
		t.Fatal("a consumed path was claimed twice")
	}
	if ClaimFile("") {
		t.Fatal("an empty path was claimed")
	}
	if _, err := os.Stat(path + ClaimMarkerSuffix); !os.IsNotExist(err) {
		t.Fatalf("claim marker survived: %v", err)
	}
}

func TestConsumeFileHandsTheContentToASingleWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "consumed")
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if data, ok := ConsumeFile(path); ok && string(data) == "payload" {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("consume winners = %d, want 1", got)
	}
	if _, ok := ConsumeFile(path); ok {
		t.Fatal("a consumed path was consumed twice")
	}
	if _, ok := ConsumeFile(""); ok {
		t.Fatal("an empty path was consumed")
	}
}

// TestClaimFileSurvivesConcurrentReaders reads the claimed file from other
// goroutines while it is being claimed. Windows opens files without
// FILE_SHARE_DELETE, so a reader holding the file refuses the winner's delete
// for as long as the read takes; the winner must still come away with the
// claim, the payload must be consumed either way — deleted, or emptied and
// therefore unclaimable — and nobody may claim it a second time.
func TestClaimFileSurvivesConcurrentReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "read-while-claimed")
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
					_, _ = os.ReadFile(path) //nolint:gosec // test-owned path
				}
			}
		}()
	}

	var winners atomic.Int32
	var claimers sync.WaitGroup
	for range 16 {
		claimers.Add(1)
		go func() {
			defer claimers.Done()
			if ClaimFile(path) {
				winners.Add(1)
			}
		}()
	}
	claimers.Wait()
	close(done)
	readers.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("claim winners = %d, want 1", got)
	}
	// The payload is consumed whether or not the delete landed: it is either
	// gone, or empty because the winner neutralised it past a reader that
	// refused the delete. A surviving byte would mean a claim that consumed
	// nothing.
	if info, err := os.Stat(path); err == nil && info.Size() != 0 {
		t.Fatalf("claimed payload survived with %d bytes", info.Size())
	}
	// Nothing holds the file now, so a second claim must both refuse — the
	// payload was already consumed — and collect whatever the winner left.
	if ClaimFile(path) {
		t.Fatal("a consumed payload was claimed a second time")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("consumed payload was not collected: %v", err)
	}
	if _, err := os.Stat(path + ClaimMarkerSuffix); !os.IsNotExist(err) {
		t.Fatalf("claim marker survived: %v", err)
	}
}

// TestClaimRefusesAnEmptiedPayload pins the rule the Windows delete fallback
// rests on: a payload an earlier winner emptied but could not yet delete is
// already consumed, so neither ClaimFile nor ConsumeFile may hand it to a
// second caller — and each collects the leftover on its way out.
func TestClaimRefusesAnEmptiedPayload(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name  string
		claim func(string) bool
	}{
		{"ClaimFile", ClaimFile},
		{"ConsumeFile", func(path string) bool { _, ok := ConsumeFile(path); return ok }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "emptied-"+tc.name)
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.claim(path) {
				t.Fatal("an emptied payload was claimed")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("emptied payload was not collected: %v", err)
			}
		})
	}
}

// TestClaimFileRefusesAHeldClaim pins the marker as the arbiter: while one
// claim is outstanding nobody else may consume the file, on every platform.
func TestClaimFileRefusesAHeldClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "held")
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	release, ok := claimMarker(path)
	if !ok {
		t.Fatal("claimMarker failed")
	}
	if ClaimFile(path) {
		t.Fatal("claimed a file whose claim is held")
	}
	if _, ok := ConsumeFile(path); ok {
		t.Fatal("consumed a file whose claim is held")
	}
	release()
	if !ClaimFile(path) {
		t.Fatal("a released claim was not reclaimable")
	}
}

func TestReplaceFileClassifiesExhaustedTransientErrors(t *testing.T) {
	sharingErr := errors.New("The process cannot access the file because it is being used by another process.")
	accessDeniedErr := errors.New("Access is denied.")
	classify := func(err error) transientFileErrorKind {
		switch {
		case errors.Is(err, sharingErr):
			return transientFileErrorSharing
		case errors.Is(err, accessDeniedErr):
			return transientFileErrorAccessDenied
		default:
			return transientFileErrorNone
		}
	}

	var attempts int
	err := replaceFileWith(func() error {
		attempts++
		return sharingErr
	}, "/tmp/target.go", classify, 25*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("expected error when sharing violation persists")
	}
	if attempts < 2 {
		t.Fatalf("expected retries before failing, got %d attempt(s)", attempts)
	}
	if !errors.Is(err, ErrSharingViolation) {
		t.Fatalf("expected ErrSharingViolation, got %v", err)
	}
	if !errors.Is(err, sharingErr) {
		t.Fatalf("expected underlying error to remain wrapped, got %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "sharing violation") {
		t.Fatalf("error must name sharing violation, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "another handle") {
		t.Fatalf("error must name another handle, got %q", err.Error())
	}

	attempts = 0
	err = replaceFileWith(func() error {
		attempts++
		return accessDeniedErr
	}, "/tmp/target.go", classify, 25*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("expected error when access denied persists")
	}
	if attempts < 2 {
		t.Fatalf("ERROR_ACCESS_DENIED must still retry, got %d attempt(s)", attempts)
	}
	if errors.Is(err, ErrSharingViolation) {
		t.Fatalf("ERROR_ACCESS_DENIED must not be wrapped as ErrSharingViolation: %v", err)
	}
	if !errors.Is(err, accessDeniedErr) {
		t.Fatalf("expected underlying access denied error to remain wrapped, got %v", err)
	}
	if !strings.Contains(err.Error(), "access denied after retrying") {
		t.Fatalf("expected access denied retry message, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "held open, pending deletion, or read-only") {
		t.Fatalf("expected possible causes in access denied message, got %q", err.Error())
	}

	nonTransient := errors.New("file not found")
	attempts = 0
	err = replaceFileWith(func() error {
		attempts++
		return nonTransient
	}, "/tmp/target.go", classify, 25*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond)
	if attempts != 1 {
		t.Fatalf("non-transient error must not retry, got %d attempts", attempts)
	}
	if errors.Is(err, ErrSharingViolation) {
		t.Fatalf("non-transient error must not wrap ErrSharingViolation: %v", err)
	}
	if !errors.Is(err, nonTransient) {
		t.Fatalf("expected underlying error, got %v", err)
	}
}
