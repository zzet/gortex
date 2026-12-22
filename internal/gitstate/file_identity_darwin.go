package gitstate

import (
	"fmt"
	"os"
	"syscall"
)

// OpenFileIdentity includes birth time to distinguish reused inode numbers.
func OpenFileIdentity(f *os.File) string { return openIdentity(f, 0) }

// OpenDirectoryIdentity binds a directory to its filesystem, inode and birth time.
func OpenDirectoryIdentity(f *os.File) string { return openIdentity(f, os.ModeDir) }

func openIdentity(f *os.File, kind os.FileMode) string {
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode().Type() != kind || st.Birthtimespec.Sec <= 0 {
		return ""
	}
	return fmt.Sprintf("darwin:%d:%d:%d:%d:%d", st.Dev, st.Ino, st.Gen, st.Birthtimespec.Sec, st.Birthtimespec.Nsec)
}
