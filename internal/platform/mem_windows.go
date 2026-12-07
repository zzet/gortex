//go:build windows

package platform

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modKernel32              = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx = modKernel32.NewProc("GlobalMemoryStatusEx")
)

// memoryStatusEx mirrors the Win32 MEMORYSTATUSEX structure (64 bytes with
// zero implicit padding and identical field offsets on amd64, arm64, and 386;
// 8-byte struct alignment on 64-bit, 4-byte on 386).
type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

// HostPhysicalMemoryBytes returns total physical RAM in bytes via
// GlobalMemoryStatusEx. Returns 0 when the syscall fails or is unavailable,
// so a caller that derives a budget from it can fall back cleanly to
// "host RAM unknown" rather than acting on a bogus figure.
func HostPhysicalMemoryBytes() uint64 {
	return hostPhysicalMemoryBytes(queryGlobalMemoryStatusEx)
}

func hostPhysicalMemoryBytes(query func(*memoryStatusEx) bool) uint64 {
	var ms memoryStatusEx
	ms.length = uint32(unsafe.Sizeof(ms))
	if !query(&ms) {
		return 0
	}
	return ms.totalPhys
}

func queryGlobalMemoryStatusEx(ms *memoryStatusEx) bool {
	if ms == nil {
		return false
	}
	if err := procGlobalMemoryStatusEx.Find(); err != nil {
		return false
	}
	r1, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(ms)))
	return r1 != 0
}
