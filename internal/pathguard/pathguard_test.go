package pathguard

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// mustSymlink creates a symlink, skipping the test when the platform will
// not make one. Windows grants symlink creation only with
// SeCreateSymbolicLinkPrivilege — an elevated process or Developer Mode —
// so an unprivileged run there would otherwise report a platform
// limitation as a defect. Everywhere else a failure is a real error.
//
// The confinement logic this package implements is platform-sensitive
// (Windows maps a symlink reparse point to ModeSymlink but a directory
// junction to ModeIrregular, and evalSymlinks normalises path case), which
// is why these tests are worth running on Windows at all rather than
// assuming the Unix result carries over.
func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on this Windows host: %v", err)
		}
		t.Fatal(err)
	}
}

func TestWithinRoot(t *testing.T) {
	root := filepath.FromSlash("/repo")
	cases := []struct {
		name string
		path string
		root string
		want bool
	}{
		{"the root itself", "/repo", root, true},
		{"a file directly inside", "/repo/main.go", root, true},
		{"a file nested inside", "/repo/pkg/sub/main.go", root, true},
		{"a parent directory", "/", root, false},
		{"a sibling directory", "/other/main.go", root, false},
		{"an escape through ..", "/repo/../etc/passwd", root, false},
		// A sibling whose name merely begins with dots is NOT an escape.
		// A naive strings.HasPrefix(rel, "..") test gets this wrong and
		// would silently drop legitimate files from the index.
		{"a sibling starting with dots", "/repo/..config/app.go", root, true},
		{"a dotted-name sibling of the root", "/..config/app.go", root, false},
		// An empty root confines nothing.
		{"empty root permits anything", "/anywhere/at/all", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := WithinRoot(filepath.FromSlash(tc.path), tc.root)
			if got != tc.want {
				t.Fatalf("WithinRoot(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
			}
		})
	}
}

func TestSymlinkEscapes(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	realFile := filepath.Join(root, "real.go")
	if err := os.WriteFile(realFile, []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}

	escaping := filepath.Join(root, "escaping.go")
	mustSymlink(t, outsideFile, escaping)
	internal := filepath.Join(root, "pkg", "internal.go")
	mustSymlink(t, realFile, internal)
	broken := filepath.Join(root, "broken.go")
	mustSymlink(t, filepath.Join(outside, "does-not-exist"), broken)
	mustSymlink(t, outside, filepath.Join(root, "outdir"))
	underOutDir := filepath.Join(root, "outdir", "secret.txt")

	// wantReal is RealPathEscapes, which also resolves intermediate
	// directories and refuses what it cannot resolve; wantConfiner is
	// Confiner.Escapes, which agrees except that a missing final component
	// is judged by its directory.
	cases := []struct {
		name         string
		path         string
		want         bool
		wantReal     bool
		wantConfiner bool
	}{
		{"a regular file never escapes", realFile, false, false, false},
		{"a link out of the root escapes", escaping, true, true, true},
		{"a link within the root does not escape", internal, false, false, false},
		{"a broken link is refused", broken, true, true, true},
		{"a missing path is left to the caller", filepath.Join(root, "absent.go"), false, true, false},
		{"a file under a directory link out of the root", underOutDir, false, true, true},
		{"a missing file under a directory link out of the root", filepath.Join(root, "outdir", "absent.go"), false, true, true},
	}
	confiner := NewConfiner(root)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SymlinkEscapes(tc.path, root); got != tc.want {
				t.Fatalf("SymlinkEscapes(%q) = %v, want %v", tc.path, got, tc.want)
			}
			// The pre-resolved variant must agree with the convenience one.
			if got := EscapesResolvedRoot(tc.path, ResolveRoot(root)); got != tc.want {
				t.Fatalf("EscapesResolvedRoot(%q) = %v, want %v", tc.path, got, tc.want)
			}
			if got := RealPathEscapes(tc.path, root); got != tc.wantReal {
				t.Fatalf("RealPathEscapes(%q) = %v, want %v", tc.path, got, tc.wantReal)
			}
			if got := confiner.Escapes(tc.path); got != tc.wantConfiner {
				t.Fatalf("Confiner.Escapes(%q) = %v, want %v", tc.path, got, tc.wantConfiner)
			}
		})
	}
}

// TestSymlinkEscapesUnderSymlinkedRoot covers the macOS /var -> /private/var
// shape: the root itself is reached through a symlink, so a plain in-repo
// file resolves to a path that does not lexically match the unresolved root.
// Without ResolveRoot on the root side, every file in such a repo would look
// like an escape and the index would come up empty.
func TestSymlinkEscapesUnderSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-root")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	linkedRoot := filepath.Join(base, "linked-root")
	mustSymlink(t, realRoot, linkedRoot)

	target := filepath.Join(realRoot, "target.go")
	if err := os.WriteFile(target, []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(realRoot, "link.go")
	mustSymlink(t, target, link)

	if SymlinkEscapes(filepath.Join(linkedRoot, "link.go"), linkedRoot) {
		t.Fatal("an in-repo link under a symlinked root must not be treated as an escape")
	}
}

// TestResolutionFailureFallsBackForPlainPaths covers volumes on which link
// resolution fails for ordinary existing paths. A path with no link below the
// root is then judged by its spelling, so the repository keeps working, while
// an actual link that cannot be resolved still fails closed.
func TestResolutionFailureFallsBackForPlainPaths(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "pkg", "plain.go")
	if err := os.WriteFile(plain, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escaping := filepath.Join(root, "escaping.go")
	mustSymlink(t, filepath.Join(outside, "secret.txt"), escaping)
	mustSymlink(t, outside, filepath.Join(root, "outdir"))
	underOutDir := filepath.Join(root, "outdir", "secret.txt")

	prev := resolveLinks
	resolveLinks = func(string) (string, error) { return "", os.ErrInvalid }
	t.Cleanup(func() { resolveLinks = prev })

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"a plain file is judged by its spelling", plain, false},
		{"a link that cannot be resolved fails closed", escaping, true},
		{"a file under a link that cannot be resolved fails closed", underOutDir, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RealPathEscapes(tc.path, root); got != tc.want {
				t.Fatalf("RealPathEscapes(%q) = %v, want %v", tc.path, got, tc.want)
			}
			if got := NewConfiner(root).Escapes(tc.path); got != tc.want {
				t.Fatalf("Confiner.Escapes(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
