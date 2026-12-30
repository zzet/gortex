//go:build windows

package pathguard

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// mustJunction creates a directory junction. Unlike a symlink it needs no
// privilege, so these tests run on every Windows host. mklink does not check
// the target, which is what makes a dangling junction or a cycle possible.
func mustJunction(t *testing.T, target, link string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s: %v: %s", link, target, err, out)
	}
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSymlinkEscapesJunction(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, "pkg"))

	mustJunction(t, outside, filepath.Join(root, "out"))
	mustJunction(t, filepath.Join(root, "pkg"), filepath.Join(root, "in"))
	mustJunction(t, filepath.Join(root, "out"), filepath.Join(root, "hop"))
	mustJunction(t, filepath.Join(outside, "does-not-exist"), filepath.Join(root, "dangling"))
	mustJunction(t, filepath.Join(root, "cycle-b"), filepath.Join(root, "cycle-a"))
	mustJunction(t, filepath.Join(root, "cycle-a"), filepath.Join(root, "cycle-b"))

	cases := []struct {
		name  string
		entry string
		want  bool
	}{
		{"a junction out of the root escapes", "out", true},
		{"a junction within the root does not escape", "in", false},
		{"a junction chained out of the root escapes", "hop", true},
		{"a dangling junction is refused", "dangling", true},
		{"a junction cycle is refused", "cycle-a", true},
		{"an ordinary directory never escapes", "pkg", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.entry)
			if got := SymlinkEscapes(path, root); got != tc.want {
				t.Fatalf("SymlinkEscapes(%q) = %v, want %v", path, got, tc.want)
			}
			if got := EscapesResolvedRoot(path, ResolveRoot(root)); got != tc.want {
				t.Fatalf("EscapesResolvedRoot(%q) = %v, want %v", path, got, tc.want)
			}
			if got := RealPathEscapes(path, root); got != tc.want {
				t.Fatalf("RealPathEscapes(%q) = %v, want %v", path, got, tc.want)
			}
			if got := NewConfiner(root).Escapes(path); got != tc.want {
				t.Fatalf("Confiner.Escapes(%q) = %v, want %v", path, got, tc.want)
			}
		})
	}
}

// TestSymlinkEscapesUnderJunctionedRoot is the junction form of the macOS
// /var -> /private/var shape. ResolveRoot leaves a junction in the root's own
// spelling, so an in-repo junction would look like an escape if only its
// target were resolved.
func TestSymlinkEscapesUnderJunctionedRoot(t *testing.T) {
	outside := t.TempDir()
	base := t.TempDir()
	realRoot := filepath.Join(base, "real", "repo")
	mustMkdir(t, filepath.Join(realRoot, "pkg"))
	mustJunction(t, filepath.Join(realRoot, "pkg"), filepath.Join(realRoot, "in"))
	mustJunction(t, outside, filepath.Join(realRoot, "out"))

	mustJunction(t, filepath.Join(base, "real"), filepath.Join(base, "alias"))
	mustJunction(t, realRoot, filepath.Join(base, "direct"))

	roots := []struct {
		name string
		root string
	}{
		{"a root beneath a junction", filepath.Join(base, "alias", "repo")},
		{"a root that is a junction", filepath.Join(base, "direct")},
	}
	for _, tc := range roots {
		t.Run(tc.name, func(t *testing.T) {
			if SymlinkEscapes(filepath.Join(tc.root, "in"), tc.root) {
				t.Fatal("an in-repo junction must not be treated as an escape")
			}
			if !SymlinkEscapes(filepath.Join(tc.root, "out"), tc.root) {
				t.Fatal("a junction out of the root must be treated as an escape")
			}
			if EscapesResolvedRoot(filepath.Join(tc.root, "in"), ResolveRoot(tc.root)) {
				t.Fatal("an in-repo junction must not be treated as an escape under a resolved root")
			}
		})
	}
}

func TestIsLink(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "main.go")
	mustWriteFile(t, file)
	dir := filepath.Join(root, "pkg")
	mustMkdir(t, dir)
	junction := filepath.Join(root, "junction")
	mustJunction(t, dir, junction)

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"a junction", junction, true},
		{"a directory", dir, false},
		{"a regular file", file, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := os.Lstat(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if got := IsLink(tc.path, info); got != tc.want {
				t.Fatalf("IsLink(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestIsLinkIgnoresOtherReparsePoints covers why ModeIrregular alone is not
// enough: Go also uses it for reparse points that redirect nothing a path walk
// can follow, such as the app execution aliases Windows keeps for Store apps.
func TestIsLinkIgnoresOtherReparsePoints(t *testing.T) {
	aliases, err := filepath.Glob(filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WindowsApps", "*.exe"))
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range aliases {
		info, err := os.Lstat(alias)
		if err != nil || info.Mode()&os.ModeIrregular == 0 {
			continue
		}
		if IsLink(alias, info) {
			t.Fatalf("IsLink(%q) = true for an app execution alias", alias)
		}
		return
	}
	t.Skip("no app execution alias on this Windows host")
}

func TestEvalLinksFollowsJunctions(t *testing.T) {
	outside := t.TempDir()
	mustWriteFile(t, filepath.Join(outside, "secret.txt"))
	mustMkdir(t, filepath.Join(outside, "nested"))
	mustJunction(t, filepath.Join(outside, "nested"), filepath.Join(outside, "back"))

	root := t.TempDir()
	mustJunction(t, outside, filepath.Join(root, "out"))
	mustJunction(t, filepath.Join(root, "out"), filepath.Join(root, "hop"))

	// outside has no junction above it, so the standard library can spell the
	// expected location independently of the code under test.
	realOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(realOutside, "secret.txt")

	cases := []struct {
		name string
		path string
		want string
	}{
		{"the junction itself", filepath.Join(root, "out"), realOutside},
		{"a file beneath a junction", filepath.Join(root, "out", "secret.txt"), secret},
		{"a chain of junctions", filepath.Join(root, "hop", "secret.txt"), secret},
		{"a junction beneath a junction", filepath.Join(root, "out", "back"), filepath.Join(realOutside, "nested")},
		{"another spelling of a path through a junction", strings.ToUpper(filepath.Join(root, "out", "secret.txt")), secret},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvalLinks(tc.path)
			if err != nil {
				t.Fatalf("EvalLinks(%q): %v", tc.path, err)
			}
			if got != tc.want {
				t.Fatalf("EvalLinks(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestEvalLinksFollowsSymlinkToJunction(t *testing.T) {
	outside := t.TempDir()
	mustWriteFile(t, filepath.Join(outside, "secret.txt"))
	root := t.TempDir()
	mustJunction(t, outside, filepath.Join(root, "out"))
	mustSymlink(t, filepath.Join(root, "out"), filepath.Join(root, "sym"))

	realOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	got, err := EvalLinks(filepath.Join(root, "sym", "secret.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(realOutside, "secret.txt"); got != want {
		t.Fatalf("EvalLinks through a symlink to a junction = %q, want %q", got, want)
	}
}

func TestEvalLinksReportsWhatDoesNotExist(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()
	mustJunction(t, outside, filepath.Join(root, "out"))
	mustJunction(t, filepath.Join(outside, "does-not-exist"), filepath.Join(root, "dangling"))

	for _, path := range []string{
		filepath.Join(root, "out", "absent.txt"),
		filepath.Join(root, "dangling"),
		filepath.Join(root, "dangling", "absent.txt"),
	} {
		if got, err := EvalLinks(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("EvalLinks(%q) = %q, %v, want a not-exist error", path, got, err)
		}
	}
}

func TestEvalLinksRefusesJunctionCycle(t *testing.T) {
	root := t.TempDir()
	mustJunction(t, filepath.Join(root, "b"), filepath.Join(root, "a"))
	mustJunction(t, filepath.Join(root, "a"), filepath.Join(root, "b"))

	if got, err := EvalLinks(filepath.Join(root, "a", "file.txt")); err == nil {
		t.Fatalf("EvalLinks through a junction cycle = %q, want an error", got)
	}
}

func TestLinkDestination(t *testing.T) {
	cases := []struct {
		name   string
		link   string
		target string
		want   string
	}{
		{"an absolute target", `C:\repo\link`, `D:\elsewhere`, `D:\elsewhere`},
		{"a UNC target", `C:\repo\link`, `\\host\share\dir`, `\\host\share\dir`},
		{"a drive-relative target", `C:\repo\link`, `D:elsewhere`, `D:elsewhere`},
		{"a target rooted on the link's volume", `D:\repo\link`, `\Windows`, `D:\Windows`},
		{"a target beside the link", `C:\repo\pkg\link`, `other`, `C:\repo\pkg\other`},
		{"a target above the link", `C:\repo\pkg\link`, `..\other`, `C:\repo\other`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := linkDestination(tc.link, tc.target); got != tc.want {
				t.Fatalf("linkDestination(%q, %q) = %q, want %q", tc.link, tc.target, got, tc.want)
			}
		})
	}
}

func TestIsNetworkOrDevicePath(t *testing.T) {
	for path, want := range map[string]bool{
		`\\server\share\x.go`:       true,
		`//server/share/x.go`:       true,
		`\\?\UNC\server\share\x.go`: true,
		`\\.\pipe\name`:             true,
		`\\?\C:\repo\x.go`:          false,
		`C:\repo\x.go`:              false,
		`repo\x.go`:                 false,
	} {
		if got := IsNetworkOrDevicePath(path); got != want {
			t.Errorf("IsNetworkOrDevicePath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestNetworkPathOutsideRoots(t *testing.T) {
	roots := []string{`\\Server\Share\repo`, `C:\work\repo`}
	for path, want := range map[string]bool{
		`\\server\share\repo\x.go`:       false, // same share, other casing
		`\\?\UNC\SERVER\share\repo\x.go`: false, // extended-length spelling
		`\\?\C:\work\repo\x.go`:          false, // local extended-length path
		`C:\elsewhere\x.go`:              false, // local: left to resolution
		`\\server\share\other\x.go`:      true,
		`\\attacker\share\x.go`:          true,
		`\\.\pipe\name`:                  true,
	} {
		if got := NetworkPathOutsideRoots(path, roots); got != want {
			t.Errorf("NetworkPathOutsideRoots(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRealPathEscapesAgreesWithResolutionOnWindows(t *testing.T) {
	base := t.TempDir()
	root, outside := filepath.Join(base, "Root"), filepath.Join(base, "outside")
	mustMkdir(t, filepath.Join(root, "pkg"))
	mustMkdir(t, outside)
	mustWriteFile(t, filepath.Join(root, "pkg", "a.go"))
	mustWriteFile(t, filepath.Join(outside, "a.go"))
	mustJunction(t, root, filepath.Join(base, "alias"))
	mustJunction(t, base, filepath.Join(base, "parent"))

	otherDrive := "Q:"
	if strings.EqualFold(filepath.VolumeName(base), otherDrive) {
		otherDrive = "R:"
	}
	check := func(name, path, root string, want bool) {
		t.Helper()
		if got, full := RealPathEscapes(path, root), resolvedPathEscapes(path, root); got != want || full != want {
			t.Errorf("%s: RealPathEscapes = %v, by resolution %v, want %v", name, got, full, want)
		}
	}
	file := filepath.Join(root, "pkg", "a.go")
	check("a plain file", file, root, false)
	check("another letter case below the root", filepath.Join(root, "PKG", "A.go"), root, false)
	check("another letter case of the root", filepath.Join(base, "rOOT", "pkg", "a.go"), root, false)
	check("another letter case of the drive", strings.ToLower(file[:1])+file[1:], root, false)
	check("forward slashes", filepath.ToSlash(file), root, false)
	check("a root that is a junction", filepath.Join(base, "alias", "pkg", "a.go"), filepath.Join(base, "alias"), false)
	check("a root beneath a junction", filepath.Join(base, "parent", "Root", "pkg", "a.go"), filepath.Join(base, "parent", "Root"), false)
	check("the root's junction against the root", filepath.Join(base, "alias", "pkg", "a.go"), root, false)
	check("a path on another drive", otherDrive+`\pkg\a.go`, root, true)

	if err := os.Rename(filepath.Join(root, "pkg"), filepath.Join(root, "kept")); err != nil {
		t.Fatal(err)
	}
	mustJunction(t, outside, filepath.Join(root, "pkg"))
	check("a parent replaced by a junction out of the root", file, root, true)
}

// Win32 drops trailing dots and spaces from a name after ".." has been applied,
// so ".. " names the directory it is written in, not that directory's parent.
func TestRealPathEscapesAgreesWithResolutionOnRewrittenNames(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "Root")
	dir := filepath.Join(root, "a long directory name")
	mustMkdir(t, dir)
	mustWriteFile(t, filepath.Join(dir, "a.go"))
	mustWriteFile(t, filepath.Join(base, "outside.go"))

	check := func(name, path, names string, want bool) {
		t.Helper()
		if got, full := RealPathEscapes(path, root), resolvedPathEscapes(path, root); got != want || full != want {
			t.Errorf("%s: RealPathEscapes(%q) = %v, by resolution %v, want %v", name, path, got, full, want)
		}
		info, err := os.Lstat(path)
		if names == "" {
			if err == nil {
				t.Errorf("%s: %q names an entry, want none", name, path)
			}
			return
		}
		named, nameErr := os.Lstat(names)
		if err != nil || nameErr != nil || !os.SameFile(info, named) {
			t.Errorf("%s: %q does not name %q: %v, %v", name, path, names, err, nameErr)
		}
	}
	file := filepath.Join(dir, "a.go")
	// Joined by hand: filepath.Join must not get to clean these.
	check("a trailing dot", file+".", file, false)
	check("a trailing space", file+" ", file, false)
	check("a directory with a trailing dot", dir+`.\a.go`, file, false)
	check("two dots and a space in the root", root+`\.. `, root, false)
	check("two dots and a space below the root", dir+`\.. `, dir, false)
	check("three dots", root+`\...`, root, false)
	check("two dots and a space on the way out", root+`\.. \outside.go`, "", true)

	t.Run("short name", func(t *testing.T) {
		long, err := windows.UTF16PtrFromString(dir)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]uint16, windows.MAX_LONG_PATH)
		n, err := windows.GetShortPathName(long, &buf[0], uint32(len(buf)))
		if err != nil {
			t.Fatal(err)
		}
		short := filepath.Base(windows.UTF16ToString(buf[:n]))
		if strings.EqualFold(short, filepath.Base(dir)) {
			t.Skip("the volume has no short names")
		}
		check("a short name", filepath.Join(root, short, "a.go"), file, false)
	})
}
