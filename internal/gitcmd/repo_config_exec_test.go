package gitcmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/testutil/hostilegit"
)

// repoCommands is every shape of git command Gortex runs inside a
// repository, grouped by what it can make git execute: index-refreshing
// commands (fsmonitor, clean filters, hooks on index write), diff-rendering
// commands (textconv, external diff, signature display) and plumbing.
var repoCommands = []struct {
	name    string
	refresh bool
	args    []string
}{
	{name: "status", args: []string{"status", "--porcelain"}},
	{name: "status-no-locks", args: []string{"--no-optional-locks", "status", "--porcelain"}},
	{name: "status-v2", args: []string{"--no-optional-locks", "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all", "--renames"}},
	{name: "update-index-refresh", refresh: true, args: []string{"update-index", "-q", "--refresh"}},
	{name: "diff-worktree", args: []string{"diff"}},
	{name: "diff-head", args: []string{"diff", "-U0", "HEAD"}},
	{name: "diff-name-status", args: []string{"diff", "--name-status", "HEAD"}},
	{name: "diff-files", args: []string{"diff-files", "-p"}},
	{name: "diff-index", args: []string{"diff-index", "-p", "HEAD"}},
	{name: "ls-files-modified", args: []string{"ls-files", "-m"}},
	{name: "log-patch", args: []string{"log", "-p", "-n", "3"}},
	{name: "log-numstat", args: []string{"log", "--numstat", "--format=%H"}},
	{name: "log-name-only", args: []string{"log", "--no-merges", "--name-only", "--format=%x00%s"}},
	{name: "show", args: []string{"show", "HEAD"}},
	{name: "blame-worktree", args: []string{"blame", "-p", "a.txt"}},
	{name: "blame-rev", args: []string{"blame", "-p", "HEAD", "--", "a.txt"}},
	{name: "rev-parse", args: []string{"rev-parse", "HEAD"}},
	{name: "worktree-list", args: []string{"worktree", "list", "--porcelain", "-z"}},
	{name: "cat-file", args: []string{"cat-file", "-p", "HEAD:a.txt"}},
	{name: "ls-tree", args: []string{"ls-tree", "-r", "HEAD"}},
}

// TestRunNeverExecutesRepositoryConfiguredPrograms runs every command shape
// in a repository whose own config points each program-executing key at a
// marker script, and requires that none of them runs. The command's own
// success is not asserted: a neutralised filter may legitimately make git
// report a difference.
func TestRunNeverExecutesRepositoryConfiguredPrograms(t *testing.T) {
	repo := hostilegit.New(t)
	for _, tc := range repoCommands {
		t.Run(tc.name, func(t *testing.T) {
			repo.Reset(t)
			repo.Dirty(t)
			if tc.refresh {
				_, _ = RunIndexRefresh(context.Background(), repo.Dir, tc.args...)
			} else {
				_, _ = Run(context.Background(), repo.Dir, tc.args...)
			}
			_, _ = RunNoLazy(context.Background(), repo.Dir, tc.args...)
			repo.RequireNotFired(t, "git "+tc.name)
		})
	}
}

// TestRunNeverExecutesNestedRepositoryPrograms covers a hostile repository
// nested inside a tracked root as a gitlink, directly and two levels down:
// commands run inside it see its config, and status in the root descends
// into it in a child git that reads the nested repository's own config.
func TestRunNeverExecutesNestedRepositoryPrograms(t *testing.T) {
	for _, layout := range []struct {
		name  string
		build func(testing.TB) (string, *hostilegit.Repo)
	}{
		{"nested", hostilegit.NewNested},
		{"deep", hostilegit.NewDeepNested},
		// A newline in a path must not be read as a separator in git's
		// output: in the root's name, in a gitlink path, and in the path of
		// an intermediate submodule hiding a nested one.
		{"newline-root", func(t testing.TB) (string, *hostilegit.Repo) { return hostilegit.NewNestedPath(t, "ro\not", "sub") }},
		{"newline-gitlink", func(t testing.TB) (string, *hostilegit.Repo) { return hostilegit.NewNestedPath(t, "root", "mi\nd/sub") }},
		{"newline-mid", func(t testing.TB) (string, *hostilegit.Repo) {
			return hostilegit.NewNestedPath(t, "root", "mi\nd", "sub")
		}},
		// A .git git accepts though a stricter reading would not: a HEAD
		// with data after the object id, and a commondir naming a directory
		// with leading or trailing spaces.
		{"trailing-head", func(t testing.TB) (string, *hostilegit.Repo) {
			root, sub := hostilegit.NewNested(t)
			sub.TrailHEAD(t)
			return root, sub
		}},
		{"spaced-commondir-leading", func(t testing.TB) (string, *hostilegit.Repo) {
			root, sub := hostilegit.NewNested(t)
			sub.MoveToCommonDir(t, " c")
			return root, sub
		}},
		{"spaced-commondir-trailing", func(t testing.TB) (string, *hostilegit.Repo) {
			root, sub := hostilegit.NewNested(t)
			sub.MoveToCommonDir(t, "c ")
			return root, sub
		}},
		// Paths through a symbolic link and then "..", which the operating
		// system resolves differently from a lexical path join.
		{"gitfile-through-symlink", func(t testing.TB) (string, *hostilegit.Repo) {
			root, sub := hostilegit.NewNested(t)
			sub.GitfileThroughSymlink(t)
			return root, sub
		}},
		{"commondir-through-symlink", func(t testing.TB) (string, *hostilegit.Repo) {
			root, sub := hostilegit.NewNested(t)
			sub.CommonDirThroughSymlink(t)
			return root, sub
		}},
	} {
		t.Run(layout.name, func(t *testing.T) {
			root, sub := layout.build(t)
			for _, tc := range repoCommands {
				t.Run(tc.name, func(t *testing.T) {
					for _, dir := range []string{sub.Dir, root} {
						sub.Reset(t)
						sub.Dirty(t)
						if tc.refresh {
							_, _ = RunIndexRefresh(context.Background(), dir, tc.args...)
						} else {
							_, _ = Run(context.Background(), dir, tc.args...)
						}
						sub.RequireNotFired(t, "git "+tc.name+" in "+dir)
					}
				})
			}
		})
	}
}

// TestRunNeverFetchesFromRepositoryConfiguredRemote reads a blob a partial
// clone does not hold. Git would lazily fetch it from the promisor remote,
// whose transport the repository chose; Gortex never fetches.
func TestRunNeverFetchesFromRepositoryConfiguredRemote(t *testing.T) {
	repo := hostilegit.NewPromisor(t)
	for _, args := range [][]string{
		{"cat-file", "-p", repo.MissingBlob},
		{"log", "-p", "-n", "1"},
		{"blame", "-p", "HEAD", "--", "big.txt"},
	} {
		repo.Reset(t)
		_, _ = Run(context.Background(), repo.Dir, args...)
		repo.RequireNotFired(t, "git "+args[0])
	}
}

// TestRunNeverExecutesUnusualSubmodulePrograms covers submodule layouts git
// still descends into: a .git that is a symbolic link to the git directory,
// and a submodule that fails the ownership check discovery applies (git's
// own child runs there with GIT_DIR=.git, which skips it).
func TestRunNeverExecutesUnusualSubmodulePrograms(t *testing.T) {
	shapes := [][]string{
		{"status", "--porcelain"},
		{"--no-optional-locks", "status", "--porcelain=v2", "-z", "--untracked-files=all"},
		{"diff", "--name-status", "HEAD"},
		{"diff-index", "--name-status", "HEAD"},
	}
	t.Run("symlinked-dotgit", func(t *testing.T) {
		root, sub := hostilegit.NewNested(t)
		moved := filepath.Join(root, ".git", "subgit")
		if err := os.Rename(filepath.Join(sub.Dir, ".git"), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, filepath.Join(sub.Dir, ".git")); err != nil {
			t.Skipf("symlink: %v", err)
		}
		for _, args := range shapes {
			sub.Reset(t)
			sub.Dirty(t)
			_, _ = Run(context.Background(), root, args...)
			sub.RequireNotFired(t, fmt.Sprintf("git %v", args))
		}
	})
	t.Run("unsafe-ownership", func(t *testing.T) {
		root, sub := hostilegit.NewNested(t)
		global := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(global, []byte("[safe]\n\tdirectory = "+root+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
		for _, args := range shapes {
			sub.Reset(t)
			sub.Dirty(t)
			_, _ = Run(context.Background(), root, args...)
			sub.RequireNotFired(t, fmt.Sprintf("git %v", args))
		}
	})
}
