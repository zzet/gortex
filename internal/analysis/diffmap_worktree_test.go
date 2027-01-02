package analysis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

	for _, scope := range []string{"unstaged", "staged", "all", "compare"} {
		t.Run(scope, func(t *testing.T) {
			_, err := MapGitDiffContext(t.Context(), nil, root, "", scope, "")
			if !errors.Is(err, ErrNotInWorkTree) {
				t.Fatalf("MapGitDiffContext on %s = %v, want ErrNotInWorkTree", root, err)
			}
			if _, _, err := MapGitDiffWithLines(nil, root, "", scope, ""); !errors.Is(err, ErrNotInWorkTree) {
				t.Fatalf("MapGitDiffWithLines on %s = %v, want ErrNotInWorkTree", root, err)
			}
			if _, err := MapGitFileChangesContext(t.Context(), root, scope, "", "a.go"); !errors.Is(err, ErrNotInWorkTree) {
				t.Fatalf("MapGitFileChangesContext on %s = %v, want ErrNotInWorkTree", root, err)
			}
		})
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
	sibling := t.TempDir()

	t.Setenv("GIT_DIR", meta)
	t.Setenv("GIT_WORK_TREE", work)
	if _, err := os.Stat(filepath.Join(work, ".git")); err == nil {
		t.Fatal("fixture is not exercising external metadata: a .git marker exists")
	}

	path := filepath.Join(work, "tracked.txt")
	if err := os.WriteFile(path, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileOnlyDiffGit(t, work, "add", "tracked.txt")
	fileOnlyDiffGit(t, work, "-c", "user.name=Gortex Test", "-c", "user.email=test@gortex.invalid",
		"-c", "commit.gpgSign=false", "commit", "-m", "baseline")
	if err := os.WriteFile(path, []byte("after\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{work, sibling} {
		diff, err := MapGitDiffContext(t.Context(), nil, dir, "", "unstaged", "")
		if err != nil || diff == nil || len(diff.ChangedFiles) != 1 || diff.ChangedFiles[0] != "tracked.txt" {
			t.Fatalf("diff rooted at %s with external Git metadata: %+v, %v", dir, diff, err)
		}
		const missingRef = "nonexistent-gortex-ref"
		_, err = MapGitDiffContext(t.Context(), nil, dir, "", "compare", missingRef)
		if err == nil || errors.Is(err, ErrNotInWorkTree) || !strings.Contains(err.Error(), missingRef) {
			t.Fatalf("bad revision rooted at %s with external Git metadata: %v", dir, err)
		}
	}
}

func TestMapGitDiffKeepsTheErrorForInvalidExplicitMetadata(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "invalid.git"))
	t.Setenv("GIT_WORK_TREE", root)
	_, err := MapGitDiffContext(t.Context(), nil, root, "", "unstaged", "")
	if err == nil || errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("invalid explicit Git metadata: %v", err)
	}
}

func TestMapGitDiffKeepsTheErrorForUnreadableMetadata(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permission bits cannot make Git metadata inaccessible")
	}
	root := t.TempDir()
	fileOnlyDiffGit(t, root, "init", "--quiet")
	meta := filepath.Join(root, ".git")
	if err := os.Chmod(meta, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(meta, 0o755) })

	_, err := MapGitDiffContext(t.Context(), nil, root, "", "unstaged", "")
	if err == nil || errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("unreadable Git metadata: %v", err)
	}
}

// A root that git cannot even enter proves nothing about the repository, so the
// diff's own error surfaces instead of the capability code.
func TestMapGitDiffKeepsTheErrorForAnUnreachableRoot(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not a git repository")
	_, err := MapGitDiffContext(t.Context(), nil, missing, "", "unstaged", "")
	if err == nil {
		t.Fatal("MapGitDiffContext on a missing root = nil, want an error")
	}
	if errors.Is(err, ErrNotInWorkTree) {
		t.Fatalf("a missing root was reported as a non-repository: %v", err)
	}

	t.Run("inaccessible", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("directory permission bits cannot make this root inaccessible")
		}
		locked := t.TempDir()
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		_, err := MapGitDiffContext(t.Context(), nil, locked, "", "unstaged", "")
		if err == nil {
			t.Fatal("MapGitDiffContext on an unreadable root = nil, want an error")
		}
		if errors.Is(err, ErrNotInWorkTree) {
			t.Fatalf("an unreadable root was reported as a non-repository: %v", err)
		}
	})
}

func TestGitDiffFailurePreservesCancellation(t *testing.T) {
	root := t.TempDir()
	outsideAnyRepository(t, root)
	diffErr := exec.Command("git", "-C", root, "diff").Run()
	var exitErr *exec.ExitError
	if !errors.As(diffErr, &exitErr) {
		t.Fatalf("fixture git diff had no process exit: %v", diffErr)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := gitDiffFailure(ctx, root, diffErr)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, diffErr) {
		t.Fatalf("cancellation between diff and probe lost the original errors: %v", err)
	}
	diffErr = fmt.Errorf("%w (%w)", diffErr, context.DeadlineExceeded)
	err = gitDiffFailure(t.Context(), root, diffErr)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, diffErr) {
		t.Fatalf("child deadline lost the original errors: %v", err)
	}
}
