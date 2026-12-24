//go:build linux

package pathkey

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestNoSymlinksPlainPaths(t *testing.T) {
	root, dir, file := plainEvalSymlinksPaths(t)
	// Probe independently: Linux kernels and sandbox policies can lack openat2.
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS}
	fd, err := unix.Openat2(unix.AT_FDCWD, root, &how)
	if err != nil {
		t.Skipf("openat2 unavailable: %v", err)
	}
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root, dir, file} {
		if !NoSymlinks(path) {
			t.Fatalf("NoSymlinks(%q) = false for a link-free existing path", path)
		}
	}
}

func TestEvalSymlinksWithoutOpenat2(t *testing.T) {
	root, dir, file := plainEvalSymlinksPaths(t)
	previous := openat2Unavailable.Swap(true)
	defer openat2Unavailable.Store(previous)

	for _, path := range []string{root, dir, file} {
		if NoSymlinks(path) {
			t.Fatalf("NoSymlinks(%q) claimed proof without openat2", path)
		}
		if got, err := EvalSymlinks(path); err != nil || got != path {
			t.Fatalf("EvalSymlinks(%q) = %q, %v; want the original path", path, got, err)
		}
	}
}
