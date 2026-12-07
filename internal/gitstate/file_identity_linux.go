package gitstate

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// OpenFileIdentity requires filesystem-supplied creation time before using an inode.
func OpenFileIdentity(f *os.File) string {
	var stat unix.Statx_t
	const fields = unix.STATX_INO | unix.STATX_BTIME | unix.STATX_TYPE
	if unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, fields, &stat) != nil || stat.Mask&fields != fields || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Btime.Sec <= 0 {
		return ""
	}
	return fmt.Sprintf("linux:%d:%d:%d:%d:%d", stat.Dev_major, stat.Dev_minor, stat.Ino, stat.Btime.Sec, stat.Btime.Nsec)
}
