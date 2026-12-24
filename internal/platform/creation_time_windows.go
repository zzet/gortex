package platform

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// MatchCreationTime gives an open, writable file the creation time in target,
// which comes from Lstat. NTFS does the same on its own when the file replaces
// the target while another program has the target open, or takes its name
// within seconds of its removal. Matching first keeps an identity that
// includes the creation time stable across the rename.
func MatchCreationTime(f *os.File, target os.FileInfo) error {
	stat, ok := target.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return fmt.Errorf("creation time of %s is unavailable", target.Name())
	}
	created := windows.Filetime(stat.CreationTime)
	return windows.SetFileTime(windows.Handle(f.Fd()), &created, nil, nil)
}
