//go:build windows

package pathkey

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// OBJ_DONT_REPARSE is not implemented on every Windows build. Once the
// kernel answers STATUS_INVALID_PARAMETER, leave every later lookup to the
// ordinary walk instead of paying for a probe that cannot succeed.
var dontReparseUnsupported atomic.Bool

func evalSymlinksPlain(path string) (string, bool) {
	normalized, ok := normalizePlainWindowsPath(path)
	if !ok || dontReparseUnsupported.Load() {
		return "", false
	}
	h, ok := openNoReparse(normalized)
	if !ok {
		return "", false
	}
	resolved, ok := finalDosPath(h, normalized)
	if err := windows.CloseHandle(h); err != nil {
		return "", false
	}
	return resolved, ok
}

func noSymlinks(path string) bool {
	normalized, ok := normalizePlainWindowsPath(path)
	if !ok || dontReparseUnsupported.Load() {
		return false
	}
	h, ok := openNoReparse(normalized)
	if !ok {
		return false
	}
	return windows.CloseHandle(h) == nil
}

// openNoReparse proves in one native resolution that every component of path
// exists and none is a reparse point. The handle is left open for the caller.
func openNoReparse(path string) (windows.Handle, bool) {
	objectName, err := windows.NewNTUnicodeString(`\??\` + path)
	if err != nil {
		return windows.InvalidHandle, false
	}
	oa := &windows.OBJECT_ATTRIBUTES{
		ObjectName: objectName,
		Attributes: windows.OBJ_DONT_REPARSE,
	}
	oa.Length = uint32(unsafe.Sizeof(*oa))
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(
		&h, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, oa, &iosb,
		nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0,
	)
	if err != nil {
		if errors.Is(err, windows.STATUS_INVALID_PARAMETER) || errors.Is(err, windows.STATUS_NOT_SUPPORTED) {
			dontReparseUnsupported.Store(true)
		}
		return windows.InvalidHandle, false
	}
	return h, true
}

// The handle follows a concurrent rename, but the mutation key must follow
// the requested name. Accept only the exact DOS spelling we opened, apart from
// the drive letter's case: filepath.EvalSymlinks returns that in upper case.
// Other case changes, 8.3 expansion and volume aliases need the ordinary walk.
func finalDosPath(h windows.Handle, input string) (string, bool) {
	// The input is shorter than 248 bytes. A longer result cannot match.
	var buf [256]uint16
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n >= uint32(len(buf)) {
		return "", false
	}
	want := strings.ToUpper(input[:1]) + input[1:]
	path, ok := strings.CutPrefix(windows.UTF16ToString(buf[:n]), `\\?\`)
	if !ok || path != want {
		return "", false
	}
	return want, true
}

// normalizePlainWindowsPath restricts the native fast proof to ordinary local
// drive paths whose Win32 and NT spellings cannot diverge. Win32 treats "/"
// as a separator, so normalize it first; any cleaning change, relative or
// extended spelling, stream name, or reserved component keeps the general
// walk (and its exact filepath.EvalSymlinks result).
func normalizePlainWindowsPath(path string) (string, bool) {
	if len(path) < 4 || len(path) >= 248 || !filepath.IsAbs(path) {
		return "", false
	}
	normalized := strings.ReplaceAll(path, "/", `\`)
	if filepath.Clean(normalized) != normalized {
		return "", false
	}
	vol := filepath.VolumeName(normalized)
	if len(vol) != 2 || vol[1] != ':' || !isASCIILetter(vol[0]) {
		return "", false
	}
	rest := normalized[len(vol):]
	if len(rest) < 2 || rest[0] != '\\' {
		return "", false
	}
	for _, part := range strings.Split(rest[1:], `\`) {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || strings.ContainsRune(part, 0) {
			return "", false
		}
		if strings.ContainsAny(part, `<>:"|?*`) {
			return "", false
		}
		if isWindowsReservedName(part) {
			return "", false
		}
	}
	return normalized, true
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isWindowsReservedName(name string) bool {
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	name = strings.TrimRight(name, " ")
	upper := strings.ToUpper(name)
	switch upper {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) &&
		upper[3] >= '1' && upper[3] <= '9' {
		return true
	}
	return false
}
