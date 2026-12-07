package gitstate

import (
	"fmt"
	"os"
	"syscall"
)

// OpenFileIdentity includes birth time to distinguish reused inode numbers.
func OpenFileIdentity(f *os.File) string {
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Birthtimespec.Sec <= 0 {
		return ""
	}
	return fmt.Sprintf("darwin:%d:%d:%d:%d:%d", st.Dev, st.Ino, st.Gen, st.Birthtimespec.Sec, st.Birthtimespec.Nsec)
}
