package indexer

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// diskSpelling returns the path of an existing folder as the file system spells
// it, which is also how FSEvents reports it. It returns dir if the system does
// not say.
func diskSpelling(dir string) string {
	fd, err := unix.Open(dir, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return dir
	}
	defer func() { _ = unix.Close(fd) }()
	// FcntlInt takes the address as a number, so the buffer must not move.
	buf := new([unix.PathMax]byte)
	var pin runtime.Pinner
	pin.Pin(buf)
	defer pin.Unpin()
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETPATH, int(uintptr(unsafe.Pointer(buf)))); err != nil {
		return dir
	}
	if path := unix.ByteSliceToString(buf[:]); path != "" {
		return path
	}
	return dir
}
