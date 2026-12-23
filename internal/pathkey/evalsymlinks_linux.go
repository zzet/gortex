//go:build linux

package pathkey

import (
	"errors"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// openat2Unavailable latches when the kernel (before 5.6) or a seccomp
// profile rejects openat2 itself, so later calls go straight to the walk.
// Older container profiles answer EPERM, not ENOSYS. A path the caller may not
// search answers EACCES, which says nothing about the call.
var openat2Unavailable atomic.Bool

func evalSymlinksPlain(path string) (string, bool) {
	if !NoSymlinks(path) {
		return "", false
	}
	return path, true
}

// RESOLVE_NO_SYMLINKS fails the whole lookup with ELOOP if any component,
// the last included, is a symbolic link or a magic link. O_PATH needs only
// search permission on the parents, the same as Lstat, and opens no device
// or FIFO. A successful open therefore proves, at one instant, the exact
// condition under which filepath.EvalSymlinks returns the path unchanged.
func noSymlinks(path string) bool {
	if openat2Unavailable.Load() {
		return false
	}
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS}
	for {
		fd, err := unix.Openat2(unix.AT_FDCWD, path, &how)
		if err == nil {
			_ = unix.Close(fd)
			return true
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
			openat2Unavailable.Store(true)
		}
		return false
	}
}
