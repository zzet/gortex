package gitcmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestReadIndexGitlinksMatchesLsFiles compares the direct index reader
// with git's own listing across index versions 2, 3 (extended flags from an
// intent-to-add entry) and 4 (prefix-compressed paths), and checks it
// declines a split index.
func TestReadIndexGitlinksMatchesLsFiles(t *testing.T) {
	root := initRepo(t)
	git := func(dir string, args ...string) string {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)
		out, err := exec.Command("git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	for _, name := range []string{"a/one", "a/two", "b", "deep/er/three"} {
		dir := filepath.Join(root, filepath.FromSlash(name))
		git(root, "init", "--quiet", dir)
		git(dir, "commit", "--quiet", "--allow-empty", "-m", "x")
	}
	for _, f := range []string{"x.go", "a/x.go", "deep/x.go"} {
		writeTestFile(t, filepath.Join(root, filepath.FromSlash(f)), "package x\n")
	}
	git(root, "add", ".")
	writeTestFile(t, filepath.Join(root, "later.go"), "package x\n")
	git(root, "add", "-N", "later.go")

	want := func() []string {
		var links []string
		for _, rec := range strings.Split(git(root, "ls-files", "--stage", "-z"), "\x00") {
			if meta, path, ok := strings.Cut(rec, "\t"); ok && strings.HasPrefix(meta, "160000 ") {
				links = append(links, path)
			}
		}
		return links
	}()
	if len(want) != 4 {
		t.Fatalf("fixture gitlinks = %v", want)
	}
	index := filepath.Join(root, ".git", "index")
	for _, version := range []string{"3", "4", "2"} {
		if version != "3" {
			git(root, "update-index", "--index-version", version)
		}
		got, ok := readIndexGitlinks(index, 20)
		if version == "2" {
			// Version 2 cannot hold the intent-to-add entry's extended
			// flags, so git keeps (or upgrades to) a readable version.
			if !ok {
				t.Fatalf("index (requested v2) not read")
			}
		} else if !ok {
			t.Fatalf("index v%s not read", version)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("index v%s gitlinks = %v, want %v", version, got, want)
		}
	}
	git(root, "update-index", "--split-index")
	if _, ok := readIndexGitlinks(index, 20); ok {
		t.Fatal("a split index must be declined")
	}
	git(root, "update-index", "--no-split-index")
	if got, ok := readIndexGitlinks(index, 20); !ok || !slices.Equal(got, want) {
		t.Fatalf("after unsplit: %v %v", got, ok)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
