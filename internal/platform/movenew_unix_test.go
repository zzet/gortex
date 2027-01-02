//go:build !windows

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The way taken where the filesystem has no exclusive rename.
func TestLinkToNewPath(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
	for _, content := range []string{"first", "second"} {
		if err := os.WriteFile(source, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		err := linkToNewPath(source, target)
		if content == "first" && err != nil {
			if errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported) {
				t.Skipf("no hard links here: %v", err)
			}
			t.Fatal(err)
		}
		if content == "second" && !errors.Is(err, os.ErrExist) {
			t.Fatalf("link onto a file = %v, want os.ErrExist", err)
		}
		if _, statErr := os.Lstat(source); errors.Is(statErr, os.ErrNotExist) != (err == nil) {
			t.Fatalf("source after %v: %v", err, statErr)
		}
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "first" {
		t.Fatalf("target = %q, %v", got, err)
	}
}
