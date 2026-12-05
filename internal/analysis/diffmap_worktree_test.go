package analysis

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A plain folder is not a work tree, and the diff says so with a sentinel a
// caller can turn into a hint instead of git's usage text.
func TestMapGitDiffReportsARootOutsideAWorkTree(t *testing.T) {
	root := t.TempDir()
	if insideWorkTree(root) {
		t.Skip("the temp dir is inside a git work tree")
	}
	_, err := MapGitDiffContext(context.Background(), nil, root, "", "unstaged", "")
	if !errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("MapGitDiffContext on %s = %v, want ErrNotInWorkTree", root, err)
	}
}

// Git resolves `.git` upwards, so a nested root must not be refused.
func TestInsideWorkTreeFollowsTheMarkerUp(t *testing.T) {
	outer := t.TempDir()
	if insideWorkTree(outer) {
		t.Skip("the temp dir is inside a git work tree")
	}
	nested := filepath.Join(outer, "pkg")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if insideWorkTree(nested) {
		t.Fatal("a folder under no .git was taken for a work tree")
	}
	if err := os.MkdirAll(filepath.Join(outer, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !insideWorkTree(nested) {
		t.Fatal("a folder under a .git was not taken for a work tree")
	}
}
