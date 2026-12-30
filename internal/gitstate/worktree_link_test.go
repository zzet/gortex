package gitstate

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// linkedFixture is a repository with one linked worktree created by Git.
func linkedFixture(t *testing.T) (root, repo, worktree, admin string) {
	t.Helper()
	root = tempRoot(t)
	repo = initRepo(t, filepath.Join(root, "repo"))
	worktree = filepath.Join(root, "wt")
	git(t, repo, "worktree", "add", "-q", "-b", "wt", worktree)
	return root, repo, worktree, filepath.Join(repo, ".git", "worktrees", "wt")
}

func writeLinkFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
}

// skipWhereDotDotIsText skips a case that needs a ".." after a symlink to start
// at the folder the symlink leads to. Windows takes "link/.." out of the path
// before it follows any link, so there the path leads to where its text says.
func skipWhereDotDotIsText(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves .. in the text of a path")
	}
}

func TestVerifyWorktreeLinkAcceptsGitWorktrees(t *testing.T) {
	check := func(t *testing.T, root, admin string) {
		t.Helper()
		if err := VerifyWorktreeLink(root, admin); err != nil {
			t.Fatalf("VerifyWorktreeLink(%s) = %v", root, err)
		}
	}
	t.Run("absolute", func(t *testing.T) {
		_, _, worktree, admin := linkedFixture(t)
		check(t, worktree, admin)
	})
	t.Run("relative", func(t *testing.T) {
		_, _, worktree, admin := linkedFixture(t)
		writeLinkFile(t, filepath.Join(worktree, ".git"), "gitdir: ../repo/.git/worktrees/wt\n")
		writeLinkFile(t, filepath.Join(admin, "gitdir"), "../../../../wt/.git\n")
		check(t, worktree, admin)

		// Relative to the folder itself, not to a symlink that leads to it.
		skipWhereDotDotIsText(t)
		alias := filepath.Join(tempRoot(t), "alias")
		symlinkOrSkip(t, worktree, alias)
		check(t, alias, admin)
	})
	t.Run("relative, written by git", func(t *testing.T) {
		root, repo, _, _ := linkedFixture(t)
		if exec.Command("git", "-C", repo, "worktree", "add", "--relative-paths", "-q", "-b", "rel", filepath.Join(root, "rel")).Run() != nil {
			t.Skip("this git has no --relative-paths")
		}
		inv, err := Inventory(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range inv.Records {
			if record.AdminName == "rel" {
				check(t, record.Path, filepath.Join(repo, ".git", "worktrees", "rel"))
				return
			}
		}
		t.Fatalf("the worktree is not listed: %+v", inv.Records)
	})
	t.Run("symlinked parents", func(t *testing.T) {
		root, _, _, _ := linkedFixture(t)
		alias := filepath.Join(tempRoot(t), "alias")
		symlinkOrSkip(t, root, alias)
		check(t, filepath.Join(alias, "wt"), filepath.Join(alias, "repo", ".git", "worktrees", "wt"))
	})
	t.Run("moved and locked", func(t *testing.T) {
		root, repo, worktree, admin := linkedFixture(t)
		moved := filepath.Join(root, "moved")
		git(t, repo, "worktree", "move", worktree, moved)
		git(t, repo, "worktree", "lock", moved)
		check(t, moved, admin)
	})
	t.Run("bare repository", func(t *testing.T) {
		root, repo, _, _ := linkedFixture(t)
		bare := filepath.Join(root, "bare.git")
		git(t, "", "clone", "-q", "--bare", repo, bare)
		worktree := filepath.Join(root, "of-bare")
		git(t, bare, "worktree", "add", "-q", worktree, "main")
		check(t, worktree, filepath.Join(bare, "worktrees", "of-bare"))
	})
	t.Run("submodule", func(t *testing.T) {
		root, repo, _, _ := linkedFixture(t)
		super := initRepo(t, filepath.Join(root, "super"))
		git(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", repo, "sub")
		worktree := filepath.Join(root, "of-sub")
		git(t, filepath.Join(super, "sub"), "worktree", "add", "-q", "-b", "of-sub", worktree)
		check(t, worktree, filepath.Join(super, ".git", "modules", "sub", "worktrees", "of-sub"))
	})
}

func TestVerifyWorktreeLinkRefusesOtherFolders(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, root, repo, worktree, admin string) (string, string){
		"no .git": func(t *testing.T, _, _, worktree, admin string) (string, string) {
			if err := os.Remove(filepath.Join(worktree, ".git")); err != nil {
				t.Fatal(err)
			}
			return worktree, admin
		},
		".git is a folder": func(t *testing.T, root, _, _, admin string) (string, string) {
			return initRepo(t, filepath.Join(root, "other")), admin
		},
		".git is a symlink": func(t *testing.T, root, _, worktree, admin string) (string, string) {
			other := filepath.Join(root, "other")
			if err := os.Mkdir(other, 0o755); err != nil {
				t.Fatal(err)
			}
			symlinkOrSkip(t, filepath.Join(worktree, ".git"), filepath.Join(other, ".git"))
			return other, admin
		},
		"another entry": func(t *testing.T, root, repo, _, admin string) (string, string) {
			second := filepath.Join(root, "second")
			git(t, repo, "worktree", "add", "-q", "-b", "second", second)
			return second, admin
		},
		"another repository": func(t *testing.T, root, _, _, admin string) (string, string) {
			other := initRepo(t, filepath.Join(root, "other"))
			worktree := filepath.Join(root, "of-other")
			git(t, other, "worktree", "add", "-q", "-b", "wt", worktree)
			return worktree, admin
		},
		"an entry that links into another repository": func(t *testing.T, root, repo, _, _ string) (string, string) {
			other := initRepo(t, filepath.Join(root, "other"))
			worktree := filepath.Join(root, "of-other")
			git(t, other, "worktree", "add", "-q", "-b", "of-other", worktree)
			entry := filepath.Join(repo, ".git", "worktrees", "linked")
			symlinkOrSkip(t, filepath.Join(other, ".git", "worktrees", "of-other"), entry)
			return worktree, entry
		},
		"a git directory that is gone": func(t *testing.T, _, _, worktree, admin string) (string, string) {
			writeLinkFile(t, filepath.Join(worktree, ".git"), "gitdir: "+admin+"-gone\n")
			return worktree, admin
		},
		// The text names worktree, the file system follows link to elsewhere.
		"a root with .. after a symlink": func(t *testing.T, root, _, worktree, admin string) (string, string) {
			elsewhere := filepath.Join(tempRoot(t), "elsewhere")
			if err := os.MkdirAll(elsewhere, 0o755); err != nil {
				t.Fatal(err)
			}
			symlinkOrSkip(t, elsewhere, filepath.Join(root, "link"))
			return filepath.Join(root, "link") + "/../" + filepath.Base(worktree), admin
		},
		"a gitdir line with .. after a symlink": func(t *testing.T, root, _, worktree, admin string) (string, string) {
			skipWhereDotDotIsText(t)
			symlinkOrSkip(t, tempRoot(t), filepath.Join(worktree, "link"))
			writeLinkFile(t, filepath.Join(worktree, ".git"), "gitdir: link/../../repo/.git/worktrees/wt\n")
			return worktree, admin
		},
		"a commondir line with .. after a symlink": func(t *testing.T, _, _, worktree, admin string) (string, string) {
			skipWhereDotDotIsText(t)
			symlinkOrSkip(t, tempRoot(t), filepath.Join(admin, "link"))
			writeLinkFile(t, filepath.Join(admin, "commondir"), "link/../../..\n")
			return worktree, admin
		},
		"no gitdir line": func(t *testing.T, _, _, worktree, admin string) (string, string) {
			writeLinkFile(t, filepath.Join(worktree, ".git"), "text\n")
			return worktree, admin
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, repo, worktree, admin := linkedFixture(t)
			folder, entry := arrange(t, root, repo, worktree, admin)
			if err := VerifyWorktreeLink(folder, entry); !errors.Is(err, ErrWorktreeNotLinked) {
				t.Fatalf("VerifyWorktreeLink = %v, want ErrWorktreeNotLinked", err)
			}
		})
	}
}

// A check that cannot be made is an error, but never the statement that the
// folder belongs to something else.
func TestVerifyWorktreeLinkCannotTell(t *testing.T) {
	undecided := func(t *testing.T, root, admin string) error {
		t.Helper()
		err := VerifyWorktreeLink(root, admin)
		if err == nil || errors.Is(err, ErrWorktreeNotLinked) {
			t.Fatalf("VerifyWorktreeLink = %v, want an undecided check", err)
		}
		return err
	}
	_, _, worktree, admin := linkedFixture(t)
	marker := filepath.Join(worktree, ".git")
	_ = undecided(t, worktree, "")
	_ = undecided(t, worktree, admin+"-gone")
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(marker, 0); err != nil {
			t.Fatal(err)
		}
		_ = undecided(t, worktree, admin)
		if err := os.Chmod(marker, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeLinkFile(t, marker, "")
	_ = undecided(t, worktree, admin)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatal(err)
	}
	if err := undecided(t, worktree, admin); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing folder = %v, want fs.ErrNotExist", err)
	}
}

func BenchmarkVerifyWorktreeLink(b *testing.B) {
	dir := b.TempDir()
	worktree, common := filepath.Join(dir, "wt"), filepath.Join(dir, "repo", ".git")
	admin := filepath.Join(common, "worktrees", "wt")
	for _, d := range []string{worktree, admin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			b.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(worktree, ".git"):   "gitdir: " + admin + "\n",
		filepath.Join(admin, "commondir"): "../..\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	for b.Loop() {
		if err := VerifyWorktreeLink(worktree, admin); err != nil {
			b.Fatal(err)
		}
	}
}

func TestInventoryReservesTheMainName(t *testing.T) {
	root, repo, _, _ := linkedFixture(t)
	git(t, repo, "worktree", "add", "-q", "-b", "other", filepath.Join(root, MainAdminName))
	inv, err := Inventory(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range inv.Records {
		if !record.IsMain && record.AdminName == MainAdminName {
			t.Fatalf("a linked worktree took the main name: %+v", record)
		}
	}
}

func TestVerifyMainFolder(t *testing.T) {
	root, repo, worktree, _ := linkedFixture(t)
	common := filepath.Join(repo, ".git")
	bare := initBareRepo(t, filepath.Join(root, "bare.git"), true)
	separate := filepath.Join(root, "separate")
	git(t, "", "init", "-q", "--separate-git-dir", filepath.Join(root, "store"), separate)
	for folder, dir := range map[string]string{repo: common, bare: bare, separate: filepath.Join(root, "store")} {
		if err := VerifyMainFolder(folder, dir); err != nil {
			t.Errorf("VerifyMainFolder(%s) = %v", folder, err)
		}
	}
	plain := filepath.Join(root, "plain")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	symlinkOrSkip(t, tempRoot(t), link)
	for _, folder := range []string{plain, worktree, separate, link + "/../repo"} {
		if err := VerifyMainFolder(folder, common); !errors.Is(err, ErrWorktreeNotLinked) {
			t.Errorf("VerifyMainFolder(%s) = %v, want ErrWorktreeNotLinked", folder, err)
		}
	}
}
