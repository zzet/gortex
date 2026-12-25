package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestGuardedFileMutationRetriesOnlyMutationErrors(t *testing.T) {
	sharing := errors.New("sharing violation")
	refused := errors.New("guard denied access")
	classify := func(err error) transientFileErrorKind {
		switch err {
		case sharing:
			return transientFileErrorSharing
		case refused:
			return transientFileErrorAccessDenied
		}
		return transientFileErrorNone
	}
	for _, action := range []string{"rename", "remove"} {
		t.Run(action, func(t *testing.T) {
			checks, attempts := 0, 0
			err := mutateFileWith(action, "target", func() error {
				checks++
				switch checks {
				case 1:
					return nil
				case 2:
					return refused
				default:
					t.Fatal("retried after guard refusal")
					return refused
				}
			}, func() error {
				attempts++
				if attempts > 1 || attempts != checks {
					t.Fatal("unguarded mutation")
				}
				return sharing
			}, classify, time.Second, 0, 0)
			if err != refused || attempts != 1 || checks != 2 {
				t.Fatalf("guard refusal = %v, checks = %d, attempts = %d", err, checks, attempts)
			}
		})
	}
}

func TestOpenRootLeafDoesNotFollowInTreeLink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(dir, "link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := OpenRootLeaf(root, "file")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	f, err = OpenRootLeaf(root, "link")
	if err != nil {
		return // O_NOFOLLOW
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link open did not return the reparse point: %v, %v", info, err)
	}
}
