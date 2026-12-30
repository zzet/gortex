package indexer

import (
	"golang.org/x/sys/windows"
	"os"
	"time"
	"unsafe"
)

// A notification orders writes through the watched name, not aliases in
// another directory. Check each admitted entry through a non-following handle
// both when recording the inventory and before reusing it.
type relationFileObservation struct {
	path     string
	identity struct {
		volume uint64
		id     [16]byte
	} // FILE_ID_INFO, including ReFS IDs
	change, created, modified windows.Filetime
	size                      uint64
}

func observeRelationFile(path string, _ os.DirEntry) (s relationFileObservation, ok bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return relationFileObservation{}, false
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return relationFileObservation{}, false
	}
	defer func() {
		if err := windows.CloseHandle(h); err != nil {
			ok = false
		}
	}()
	var stat windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &stat) != nil || stat.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || stat.NumberOfLinks != 1 {
		return relationFileObservation{}, false
	}
	if windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&s.identity)), uint32(unsafe.Sizeof(s.identity))) != nil || s.identity.id == [16]byte{} {
		return relationFileObservation{}, false
	}
	// FILE_BASIC_INFO.ChangeTime also catches a link added and removed
	// between reads even if the writer restored LastWriteTime.
	var basic struct {
		// FILE_BASIC_INFO requires LARGE_INTEGER alignment. Filetime has
		// only uint32 alignment, which can cause ERROR_NOACCESS under -race.
		_                                   [0]int64
		created, accessed, written, changed windows.Filetime
		attributes, padding                 uint32
	}
	if windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))) != nil || basic.changed == (windows.Filetime{}) {
		return relationFileObservation{}, false
	}
	s.path, s.change, s.created, s.modified = path, basic.changed, basic.created, basic.written
	s.size = uint64(stat.FileSizeHigh)<<32 | uint64(stat.FileSizeLow)
	return s, true
}

func (s relationFileObservation) ambiguous(cutoff time.Time) bool {
	return s.change.Nanoseconds()%int64(time.Second) == 0 || s.change.Nanoseconds() >= cutoff.UnixNano()
}
