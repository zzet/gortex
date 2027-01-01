//go:build windows

package pathkey

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestEvalSymlinksMatchesFilepathWindowsSpellings(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "Mixed Case Dir", "Sub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "File.Go")
	if err := os.WriteFile(file, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		"plain file":     file,
		"plain dir":      dir,
		"plain root":     base,
		"forward slash":  filepath.ToSlash(file),
		"mixed slash":    strings.Replace(file, `\`, `/`, 1),
		"upper":          filepath.Join(strings.ToUpper(base), strings.ToUpper(`Mixed Case Dir`), "SUB", "FILE.GO"),
		"lower":          filepath.Join(strings.ToLower(base), "mixed case dir", "sub", "file.go"),
		"missing leaf":   filepath.Join(dir, "missing.go"),
		"file as parent": filepath.Join(file, "child"),
		"relative":       "relative/path",
		"unclean":        dir + string(filepath.Separator) + ".." + string(filepath.Separator) + "Sub",
		"double slash":   base + string(filepath.Separator) + string(filepath.Separator) + "Mixed Case Dir",
		"drive root":     filepath.VolumeName(base) + string(filepath.Separator),
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) { checkWindowsSpelling(t, path) })
	}
	t.Run("short name", func(t *testing.T) {
		checkWindowsSpelling(t, windowsShortPath(t, file))
	})
}

func checkWindowsSpelling(t *testing.T, path string) {
	t.Helper()
	want, wantErr := filepath.EvalSymlinks(path)
	got, gotErr := EvalSymlinks(path)
	if got != want || (gotErr == nil) != (wantErr == nil) || (gotErr != nil && gotErr.Error() != wantErr.Error()) {
		t.Fatalf("EvalSymlinks(%q) = %q, %v; filepath.EvalSymlinks = %q, %v", path, got, gotErr, want, wantErr)
	}
}

// Probe the kernel directly so a broken production fast path fails the test
// instead of being mistaken for an unsupported system.
func requireNoReparse(t *testing.T, path string) {
	t.Helper()
	name, err := windows.NewNTUnicodeString(`\??\` + path)
	if err != nil {
		t.Fatal(err)
	}
	oa := windows.OBJECT_ATTRIBUTES{ObjectName: name, Attributes: windows.OBJ_DONT_REPARSE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	if err := windows.NtCreateFile(&h, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, &oa, &iosb,
		nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
		t.Skipf("OBJ_DONT_REPARSE unavailable for the test path: %v", err)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
}

func TestNoSymlinksWindowsPlainAndLinks(t *testing.T) {
	base, dir, file := plainEvalSymlinksPaths(t)
	t.Run("plain", func(t *testing.T) {
		requireNoReparse(t, file)
		for _, path := range []string{base, dir, file} {
			if !NoSymlinks(path) {
				t.Fatalf("NoSymlinks(%q) = false for a link-free existing path", path)
			}
			if resolved, ok := EvalSymlinksPlain(path); !ok || resolved != path {
				t.Fatalf("EvalSymlinksPlain(%q) = %q, %t; want the plain path", path, resolved, ok)
			}
		}
		if resolved, ok := EvalSymlinksPlain(filepath.ToSlash(file)); !ok || resolved != file {
			t.Fatalf("EvalSymlinksPlain(forward slash) = %q, %t; want %q", resolved, ok, file)
		}
		// Editors often send c:\..., which must not cost the walk as well.
		lower := strings.ToLower(file[:1]) + file[1:]
		if resolved, ok := EvalSymlinksPlain(lower); !ok || resolved != strings.ToUpper(file[:1])+file[1:] {
			t.Fatalf("EvalSymlinksPlain(%q) = %q, %t; want an upper-case drive letter", lower, resolved, ok)
		}
		checkWindowsSpelling(t, lower)
	})
	for name, path := range map[string]string{
		"missing":  filepath.Join(dir, "missing.go"),
		"relative": "main.go",
		"unclean":  dir + `\..\nested\file.go`,
	} {
		if NoSymlinks(path) {
			t.Fatalf("NoSymlinks(%q) = true for %s", path, name)
		}
	}

	t.Run("symlink", func(t *testing.T) {
		sym := filepath.Join(base, "sym.go")
		if err := os.Symlink(file, sym); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if NoSymlinks(sym) {
			t.Fatalf("NoSymlinks(%q) = true for a symlink", sym)
		}
		checkWindowsSpelling(t, sym)
	})

	outside := t.TempDir()
	junction := filepath.Join(base, "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	if NoSymlinks(junction) {
		t.Fatalf("NoSymlinks(%q) = true for a junction", junction)
	}
	through := filepath.Join(junction, "file.txt")
	if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if NoSymlinks(through) {
		t.Fatalf("NoSymlinks(%q) = true beneath a junction", through)
	}
	checkWindowsSpelling(t, through)
}

func TestEvalSymlinksWindowsWithoutNativeProof(t *testing.T) {
	_, _, file := plainEvalSymlinksPaths(t)
	previous := dontReparseUnsupported.Swap(true)
	defer dontReparseUnsupported.Store(previous)
	if NoSymlinks(file) {
		t.Fatal("claimed proof with native resolution disabled")
	}
	if _, ok := EvalSymlinksPlain(file); ok {
		t.Fatal("accepted a path with native resolution disabled")
	}
	checkWindowsSpelling(t, strings.ToLower(file))
}

func TestWindowsRenamedHandleCannotRedirectResolution(t *testing.T) {
	for _, kind := range []string{"file", "parent"} {
		t.Run(kind, func(t *testing.T) {
			_, dir, file := plainEvalSymlinksPaths(t)
			path := file
			if kind == "parent" {
				path = dir
			}
			requireNoReparse(t, path)
			h, ok := openNoReparse(path)
			if !ok {
				t.Fatal("could not open plain path")
			}
			defer func() {
				if err := windows.CloseHandle(h); err != nil {
					t.Error(err)
				}
			}()
			// Simulate a rename between NtCreateFile and GetFinalPathNameByHandle.
			if err := os.Rename(path, path+"-moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("replacement"), 0o644); err != nil {
				t.Fatal(err)
			}
			if got, ok := finalDosPath(h, path); ok && got != path {
				t.Fatalf("resolution of %q followed the old handle to %q", path, got)
			}
		})
	}
}

func windowsShortPath(t *testing.T, path string) string {
	t.Helper()
	in, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Skipf("short path input: %v", err)
	}
	buf := make([]uint16, 512)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil {
		t.Skipf("short path unavailable: %v", err)
	}
	if n >= uint32(len(buf)) {
		t.Skip("short name exceeds test buffer")
	}
	short := windows.UTF16ToString(buf[:n])
	if short == path {
		t.Skip("volume has short names disabled")
	}
	return short
}
