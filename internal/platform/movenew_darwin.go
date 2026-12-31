package platform

import "golang.org/x/sys/unix"

func renameExclusive(oldpath, newpath string) error {
	return unix.RenamexNp(oldpath, newpath, unix.RENAME_EXCL)
}
