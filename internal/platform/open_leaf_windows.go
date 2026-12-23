package platform

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// OpenRootLeaf opens one entry for reading without following a reparse point.
// As with Lstat, callers must reject a non-regular handle before reading.
func OpenRootLeaf(dir *os.Root, name string) (*os.File, error) {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." {
		return nil, os.ErrInvalid
	}
	return dir.OpenFile(name, os.O_RDONLY|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// HasSingleLink reports whether the open file has exactly one directory entry.
func HasSingleLink(f *os.File) bool {
	var stat windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &stat) == nil && stat.NumberOfLinks == 1
}
