//go:build unix

package platform

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// OpenRootLeaf opens one entry for reading without following a symlink.
// Root.OpenFile itself resolves relative symlinks within the root, even
// when passed O_NOFOLLOW. Only accept a single component for openat.
func OpenRootLeaf(dir *os.Root, name string) (*os.File, error) {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." {
		return nil, os.ErrInvalid
	}
	parent, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// HasSingleLink reports whether the open file has exactly one directory entry.
func HasSingleLink(f *os.File) bool {
	var stat unix.Stat_t
	return unix.Fstat(int(f.Fd()), &stat) == nil && stat.Nlink == 1
}
