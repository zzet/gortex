//go:build !windows

package platform

import (
	"errors"
	"os"
	"syscall"
)

// moveToNewPath prefers the kernel's exclusive rename. A filesystem without
// one, such as NFS, answers EINVAL or "not supported"; there a hard link does
// the same job, because link(2) never replaces an existing name either.
func moveToNewPath(oldpath, newpath string) error {
	err := renameExclusive(oldpath, newpath)
	for errors.Is(err, syscall.EINTR) {
		err = renameExclusive(oldpath, newpath)
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return linkToNewPath(oldpath, newpath)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

func linkToNewPath(oldpath, newpath string) error {
	if err := os.Link(oldpath, newpath); err != nil {
		return err
	}
	// newpath is complete now. A leftover oldpath is only a second name.
	_ = os.Remove(oldpath)
	return nil
}
