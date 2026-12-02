//go:build windows

package platform

import (
	"testing"
	"unsafe"
)

func TestMemoryStatusExLayout(t *testing.T) {
	if got := unsafe.Sizeof(memoryStatusEx{}); got != 64 {
		t.Fatalf("unsafe.Sizeof(memoryStatusEx{}) = %d, want 64", got)
	}
	if got := unsafe.Offsetof(memoryStatusEx{}.length); got != 0 {
		t.Fatalf("unsafe.Offsetof(memoryStatusEx{}.length) = %d, want 0", got)
	}
	if got := unsafe.Offsetof(memoryStatusEx{}.totalPhys); got != 8 {
		t.Fatalf("unsafe.Offsetof(memoryStatusEx{}.totalPhys) = %d, want 8", got)
	}
	if got := unsafe.Offsetof(memoryStatusEx{}.availExtendedVirtual); got != 56 {
		t.Fatalf("unsafe.Offsetof(memoryStatusEx{}.availExtendedVirtual) = %d, want 56", got)
	}
}

func TestHostPhysicalMemoryBytesHelper(t *testing.T) {
	t.Run("success initializes length and returns totalPhys", func(t *testing.T) {
		const want = uint64(32) << 30
		var seenLen uint32
		got := hostPhysicalMemoryBytes(func(ms *memoryStatusEx) bool {
			seenLen = ms.length
			ms.totalPhys = want
			return true
		})
		if seenLen != 64 {
			t.Fatalf("ms.length passed to query = %d, want 64", seenLen)
		}
		if got != want {
			t.Fatalf("hostPhysicalMemoryBytes() = %d, want %d", got, want)
		}
	})

	t.Run("failure returns zero even if query mutates totalPhys", func(t *testing.T) {
		got := hostPhysicalMemoryBytes(func(ms *memoryStatusEx) bool {
			if ms.length != 64 {
				t.Errorf("ms.length passed to query = %d, want 64", ms.length)
			}
			ms.totalPhys = uint64(16) << 30
			return false
		})
		if got != 0 {
			t.Fatalf("hostPhysicalMemoryBytes() on failure = %d, want 0", got)
		}
	})

	t.Run("queryGlobalMemoryStatusEx nil returns false", func(t *testing.T) {
		if queryGlobalMemoryStatusEx(nil) {
			t.Fatal("queryGlobalMemoryStatusEx(nil) = true, want false")
		}
	})

	t.Run("queryGlobalMemoryStatusEx zero length fails with r1 == 0", func(t *testing.T) {
		var ms memoryStatusEx
		if queryGlobalMemoryStatusEx(&ms) {
			t.Fatal("queryGlobalMemoryStatusEx(&memoryStatusEx{}) = true, want false")
		}
	})
}

func TestHostPhysicalMemoryBytesLiveWindows(t *testing.T) {
	const (
		minPlausible = uint64(64) << 20 // 64 MiB
		maxPlausible = uint64(1) << 60  // 1 EiB
	)
	for i := range 2 {
		got := HostPhysicalMemoryBytes()
		if got < minPlausible || got > maxPlausible {
			t.Fatalf("call %d: HostPhysicalMemoryBytes() = %d, want in [%d, %d]",
				i+1, got, minPlausible, maxPlausible)
		}
	}
}
