//go:build windows

package platform

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// classifyTransientFileError classifies Windows file errors that may clear on
// retry: sharing/lock/mapped-file errors are known handle-contention failures,
// whereas ERROR_ACCESS_DENIED can indicate an open handle, pending deletion,
// or a real permission problem. ERROR_FILE_NOT_FOUND is deliberately absent: a
// vanished file means somebody else already claimed it, and waiting cannot
// bring it back.
func classifyTransientFileError(err error) transientFileErrorKind {
	for _, code := range [...]syscall.Errno{
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_USER_MAPPED_FILE,
	} {
		if errors.Is(err, code) {
			return transientFileErrorSharing
		}
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return transientFileErrorAccessDenied
	}
	return transientFileErrorNone
}
