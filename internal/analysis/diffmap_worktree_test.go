package analysis

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// outsideAnyRepository skips a test whose temp dir happens to sit inside a
// repository, which some CI checkouts do.
func outsideAnyRepository(t *testing.T, dir string) {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Output()
	if err == nil && strings.TrimSpace(string(out)) == "true" {
		t.Skipf("%s is inside a git work tree", dir)
	}
}

// A folder under no repository is the one case the capability error answers.
func TestMapGitDiffReportsARootOutsideAWorkTree(t *testing.T) {
	root := t.TempDir()
	outsideAnyRepository(t, root)

	_, err := MapGitDiffContext(context.Background(), nil, root, "", "unstaged", "")
	if !errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("MapGitDiffContext on %s = %v, want ErrNotInWorkTree", root, err)
	}
	if _, _, err := MapGitDiffWithLines(nil, root, "", "unstaged", ""); !errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("MapGitDiffWithLines on %s = %v, want ErrNotInWorkTree", root, err)
	}
}

// A relative root resolves through git, which walks its parents. A preflight
// that stops at "." calls a repository it is standing in a non-repository.
func TestMapGitDiffAcceptsARelativeRootInASubdirectory(t *testing.T) {
	root := fileOnlyDiffFixture(t)
	nested := filepath.Join(root, "pkg")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nested)

	if _, err := MapGitDiffContext(context.Background(), nil, ".", "", "unstaged", ""); err != nil {
		t.Fatalf("a relative root inside %s was refused: %v", root, err)
	}
}

// Git metadata named only by the environment (GIT_DIR/GIT_WORK_TREE) is a work
// tree with no marker under it. Git must decide, not a `.git` walk.
func TestMapGitDiffFollowsGitDirFromTheEnvironment(t *testing.T) {
	work := t.TempDir()
	outsideAnyRepository(t, work)
	meta := filepath.Join(t.TempDir(), "meta.git")
	fileOnlyDiffGit(t, filepath.Dir(meta), "init", "--quiet", "--bare", meta)

	t.Setenv("GIT_DIR", meta)
	t.Setenv("GIT_WORK_TREE", work)
	if _, err := os.Stat(filepath.Join(work, ".git")); err == nil {
		t.Fatal("fixture is not exercising external metadata: a .git marker exists")
	}

	if _, err := MapGitDiffContext(context.Background(), nil, work, "", "unstaged", ""); err != nil {
		t.Fatalf("a work tree with GIT_DIR in the environment was refused: %v", err)
	}
}

// A root that git cannot even enter proves nothing about the repository, so the
// diff's own error surfaces instead of the capability code.
func TestMapGitDiffKeepsTheErrorForAnUnreachableRoot(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	_, err := MapGitDiffContext(context.Background(), nil, missing, "", "unstaged", "")
	if err == nil {
		t.Fatal("MapGitDiffContext on a missing root = nil, want an error")
	}
	if errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("a missing root was reported as a non-repository: %v", err)
	}

	if os.Geteuid() == 0 {
		t.Skip("root can read a 0000 directory, so the inaccessible case cannot be provoked")
	}
	locked := t.TempDir()
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	_, err = MapGitDiffContext(context.Background(), nil, locked, "", "unstaged", "")
	if err == nil {
		t.Fatal("MapGitDiffContext on an unreadable root = nil, want an error")
	}
	if errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("an unreadable root was reported as a non-repository: %v", err)
	}
}
