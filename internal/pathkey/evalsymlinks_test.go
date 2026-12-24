package pathkey

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func plainEvalSymlinksPaths(t *testing.T) (root, dir, file string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(root, "real", "nested")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(dir, "file.go")
	if err := os.WriteFile(file, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, dir, file
}

func TestEvalSymlinksMatchesFilepath(t *testing.T) {
	root, dir, file := plainEvalSymlinksPaths(t)
	cases := map[string]string{
		"root":           root,
		"plain dir":      dir,
		"plain file":     file,
		"missing leaf":   filepath.Join(dir, "missing.go"),
		"file as parent": filepath.Join(file, "child"),
		"relative":       "relative/path",
		"unclean":        dir + string(filepath.Separator) + ".." + string(filepath.Separator) + "nested",
		"double slash":   root + string(filepath.Separator) + string(filepath.Separator) + "real",
	}
	links := runtime.GOOS != "windows"
	if links {
		if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "alias")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(file, filepath.Join(dir, "leaf-link.go")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, "dangling")); err != nil {
			t.Fatal(err)
		}
		cases["link in middle"] = filepath.Join(root, "alias", "nested", "file.go")
		cases["link leaf"] = filepath.Join(dir, "leaf-link.go")
		cases["dangling link"] = filepath.Join(root, "dangling")
		cases["link then dotdot"] = filepath.Join(root, "alias") + string(filepath.Separator) + ".." + string(filepath.Separator) + "real"
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			want, wantErr := filepath.EvalSymlinks(path)
			got, gotErr := EvalSymlinks(path)
			if got != want || (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("EvalSymlinks(%q) = %q, %v; filepath.EvalSymlinks = %q, %v", path, got, gotErr, want, wantErr)
			}
			if gotErr != nil && wantErr != nil && gotErr.Error() != wantErr.Error() {
				t.Fatalf("EvalSymlinks(%q) error %v, want %v", path, gotErr, wantErr)
			}
		})
	}
	if runtime.GOOS != "linux" {
		return
	}
	for _, name := range []string{"missing leaf", "file as parent", "relative", "unclean", "double slash", "link in middle", "link leaf", "dangling link", "link then dotdot"} {
		if NoSymlinks(cases[name]) {
			t.Fatalf("NoSymlinks(%q) = true for case %q", cases[name], name)
		}
	}
}
