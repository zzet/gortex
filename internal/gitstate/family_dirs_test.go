package gitstate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func familyDirsGit(t testing.TB, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root, "-c", "commit.gpgsign=false", "-c", "core.hooksPath="}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func familyDirsFixture(t testing.TB) (primary, linked string) {
	t.Helper()
	parent := t.TempDir()
	primary, linked = filepath.Join(parent, "primary root"), filepath.Join(parent, "linked root")
	familyDirsGit(t, parent, "init", primary)
	familyDirsGit(t, primary, "config", "user.name", "Gortex Test")
	familyDirsGit(t, primary, "config", "user.email", "test@gortex.invalid")
	familyDirsGit(t, primary, "commit", "--allow-empty", "-m", "baseline")
	familyDirsGit(t, primary, "worktree", "add", "--detach", linked, "HEAD")
	return primary, linked
}

func familyDirsSameDirectory(t testing.TB, actual, expected string) {
	t.Helper()
	if !filepath.IsAbs(actual) {
		t.Fatalf("Git directory is not absolute: %q", actual)
	}
	a, err := os.Stat(actual)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(expected)
	if err != nil {
		t.Fatal(err)
	}
	if !a.IsDir() || !b.IsDir() || !os.SameFile(a, b) {
		t.Fatalf("Git directory %q does not identify %q", actual, expected)
	}
}

func TestCheckoutBoundary(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	primary, linked := familyDirsFixture(t)
	for _, root := range []string{primary, linked} {
		boundary := NewCheckoutBoundary(root)
		nested := filepath.Join(root, "copies", "feature")
		familyDirsGit(t, root, "worktree", "add", "--detach", nested, "HEAD")
		if boundary.NestedRoot(root) || boundary.NestedFile("src/index.ts") ||
			!boundary.NestedRoot(nested) || !boundary.NestedFile("copies/feature/pkg/tsconfig.json") {
			t.Fatalf("incorrect checkout ownership under %s", root)
		}
		familyDirsGit(t, root, "init", "independent")
		familyDirsGit(t, root, "init", "--separate-git-dir", filepath.Join(t.TempDir(), "gitdir"), "sub")
		if boundary.NestedFile("independent/tsconfig.json") || boundary.NestedFile("sub/pkg/tsconfig.json") {
			t.Fatalf("pruned a different Git family under %s", root)
		}
	}
	bare := filepath.Join(t.TempDir(), "hub")
	familyDirsGit(t, primary, "clone", "--bare", primary, bare)
	familyDirsGit(t, bare, "worktree", "add", "--detach", filepath.Join(bare, "main"), "HEAD")
	if !NewCheckoutBoundary(bare).NestedFile("main/tsconfig.json") {
		t.Fatal("bare hub admitted a linked checkout")
	}
}

func TestReadLinkedCheckoutMarker(t *testing.T) {
	primary, linked := familyDirsFixture(t)
	for _, dir := range []string{primary, linked, t.TempDir()} {
		want, ok := checkoutMarkerRoot(dir)
		if root, found := CheckoutMarkerRoot(dir); root != want || found != ok {
			t.Errorf("CheckoutMarkerRoot(%q) = (%q, %t), want (%q, %t)", dir, root, found, want, ok)
		}
	}
	common := filepath.Join(primary, ".git")
	t.Run("reciprocal", func(t *testing.T) {
		got, candidate := ReadLinkedCheckoutMarker(linked)
		if !candidate {
			t.Fatal("reciprocal marker is missing linked checkout evidence")
		}
		familyDirsSameDirectory(t, got, common)
		familyDirsSameDirectory(t, LinkedCheckoutMain(linked), primary)
	})
	t.Run("copied marker", func(t *testing.T) {
		copied := t.TempDir()
		marker, err := os.ReadFile(filepath.Join(linked, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copied, ".git"), marker, 0o644); err != nil {
			t.Fatal(err)
		}
		if got, candidate := ReadLinkedCheckoutMarker(copied); got != "" || !candidate {
			t.Fatalf("copied marker = (%q, %t), want a candidate without a common dir", got, candidate)
		}
		if main := LinkedCheckoutMain(copied); main != "" {
			t.Fatalf("copied marker reported main checkout %q", main)
		}
	})
	t.Run("symlinked worktrees directory", func(t *testing.T) {
		primary, linked := familyDirsFixture(t)
		common := filepath.Join(primary, ".git")
		worktrees := filepath.Join(common, "worktrees")
		moved := worktrees + "-real"
		if err := os.Rename(worktrees, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, worktrees); err != nil {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		got, candidate := ReadLinkedCheckoutMarker(linked)
		if !candidate {
			t.Fatal("marker through the admin symlink is missing linked checkout evidence")
		}
		familyDirsSameDirectory(t, got, common)
		familyDirsSameDirectory(t, LinkedCheckoutMain(linked), primary)
	})
	t.Run("bare repository named dotgit", func(t *testing.T) {
		base := t.TempDir()
		bare := filepath.Join(base, ".git")
		linked := filepath.Join(base, "linked")
		familyDirsGit(t, base, "clone", "--bare", primary, bare)
		familyDirsGit(t, bare, "worktree", "add", "--detach", linked, "HEAD")
		got, candidate := ReadLinkedCheckoutMarker(linked)
		if !candidate {
			t.Fatal("bare family marker is missing linked checkout evidence")
		}
		familyDirsSameDirectory(t, got, bare)
		if main := LinkedCheckoutMain(linked); main != "" {
			t.Fatalf("bare family reported main checkout %q", main)
		}
	})
}

func TestResolveFamilyDirsMatchesMainLinkedAndSubdirectory(t *testing.T) {
	primary, linked := familyDirsFixture(t)
	// CI may keep the repository on D: and temporary directories on C:.
	// Stay on the fixture's volume so relative-path coverage runs on Windows.
	t.Chdir(filepath.Dir(primary))
	for _, root := range []string{primary, linked} {
		inv, err := Inventory(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		subdir := filepath.Join(root, "nested", "source")
		if err := os.MkdirAll(subdir, 0o755); err != nil {
			t.Fatal(err)
		}
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		relative, err := filepath.Rel(cwd, subdir)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{root, subdir, relative} {
			gitDir, commonDir, err := ResolveFamilyDirs(t.Context(), path)
			if err != nil {
				t.Fatalf("resolve %q: %v", path, err)
			}
			familyDirsSameDirectory(t, gitDir, inv.GitDir)
			familyDirsSameDirectory(t, commonDir, filepath.Join(primary, ".git"))
			// The marker read must name the same family key without Git.
			markerRoot, markerCommonDir, ok := MarkerCommonDir(path)
			if !ok || markerCommonDir != commonDir {
				t.Fatalf("marker of %q names common dir %q (ok=%v), Git names %q", path, markerCommonDir, ok, commonDir)
			}
			familyDirsSameDirectory(t, markerRoot, root)
		}
	}
}

func TestResolveFamilyDirsUnavailableHasNoBinding(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"", root, filepath.Join(root, "missing")} {
		gitDir, commonDir, err := ResolveFamilyDirs(t.Context(), path)
		if !errors.Is(err, ErrInventoryUnavailable) || gitDir != "" || commonDir != "" {
			t.Fatalf("unavailable path %q returned %q, %q, %v", path, gitDir, commonDir, err)
		}
		if root, commonDir, ok := MarkerCommonDir(path); ok {
			t.Fatalf("path %q outside Git has a marker at %q naming %q", path, root, commonDir)
		}
	}
}

func TestResolveFamilyDirsPreservesContextFailure(t *testing.T) {
	root := t.TempDir()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	for _, ctx := range []context.Context{canceled, expired} {
		gitDir, commonDir, err := ResolveFamilyDirs(ctx, root)
		if !errors.Is(err, ctx.Err()) || !errors.Is(err, ErrInventoryUnavailable) || gitDir != "" || commonDir != "" {
			t.Fatalf("context failure returned %q, %q, %v", gitDir, commonDir, err)
		}
	}
}

func BenchmarkResolveFamilyDirs(b *testing.B) {
	_, linked := familyDirsFixture(b)
	for _, mode := range []string{"inventory", "directories_only"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if mode == "inventory" {
					if _, err := Inventory(b.Context(), linked); err != nil {
						b.Fatal(err)
					}
				} else if _, _, err := ResolveFamilyDirs(b.Context(), linked); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestMarkerCommonDirPreservesRejectedMarkerEvidence(t *testing.T) {
	for _, marker := range []string{".git", "commondir"} {
		for _, kind := range []string{"oversized", "directory", "empty", "symlink"} {
			t.Run(marker+"/"+kind, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, ".git")
				if marker == "commondir" {
					if err := os.Mkdir(path, 0o755); err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(path, marker)
				}
				switch kind {
				case "oversized":
					if err := os.WriteFile(path, []byte(strings.Repeat("x", maxWorktreeMarkerBytes+1)), 0o644); err != nil {
						t.Fatal(err)
					}
				case "directory":
					// A .git directory is valid; commondir directories are not.
					if marker == ".git" {
						t.Skip("valid main-checkout marker")
					}
					if err := os.Mkdir(path, 0o755); err != nil {
						t.Fatal(err)
					}
				case "empty":
					if err := os.WriteFile(path, nil, 0o644); err != nil {
						t.Fatal(err)
					}
				case "symlink":
					if err := os.Symlink("missing", path); err != nil {
						t.Skipf("symlink unavailable: %v", err)
					}
				}
				gotRoot, common, ok := MarkerCommonDir(root)
				if ok || common != "" || gotRoot != root {
					t.Fatalf("unsafe marker lost evidence: root=%q common=%q ok=%v", gotRoot, common, ok)
				}
			})
		}
	}
}
