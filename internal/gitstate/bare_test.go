package gitstate

import (
	"path/filepath"
	"testing"
)

func TestConfigCoreBare(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   bool
	}{
		{"git init --bare", "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n", true},
		{"normal checkout", "[core]\n\tbare = false\n\tlogallrefupdates = true\n", false},
		{"absent", "[core]\n\tfilemode = true\n", false},
		{"key case and spacing", "[Core]\n  BARE=yes ; comment\n", true},
		{"bare key without value", "[core]\n\tbare\n", true},
		{"last assignment wins", "[core]\n\tbare = true\n[core]\n\tbare = false\n", false},
		{"other section", "[remote \"origin\"]\n\tbare = true\n", false},
		{"subsection is not core", "[core \"x\"]\n\tbare = true\n", false},
		{"key on header line", "[core] bare = true\n", true},
		{"commented out", "[core]\n#\tbare = true\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := configCoreBare([]byte(tc.config)); got != tc.want {
				t.Fatalf("configCoreBare(%q) = %v, want %v", tc.config, got, tc.want)
			}
		})
	}
}

// The `repo/.git` bare layout (`git clone --bare <url> repo/.git`, worktrees
// beside it) names its shared git directory `.git` like a normal checkout.
// Only core.bare tells them apart: repo/ is nobody's working copy, so a
// worktree of it has no main checkout.
func TestBareDotGitLayoutHasNoMainCheckout(t *testing.T) {
	root := tempRoot(t)
	seed := initRepo(t, filepath.Join(root, "seed"))
	repo := filepath.Join(root, "repo")
	git(t, "", "clone", "-q", "--bare", "--", seed, filepath.Join(repo, ".git"))
	main := filepath.Join(repo, "main")
	git(t, repo, "worktree", "add", "-q", main, "main")

	if !IsBareGitDir(filepath.Join(repo, ".git")) {
		t.Fatal("repo/.git is a bare clone; IsBareGitDir reported false")
	}
	if IsBareGitDir(filepath.Join(seed, ".git")) {
		t.Fatal("a normal checkout's .git reported bare")
	}
	if got := LinkedCheckoutMain(main); got != "" {
		t.Fatalf("LinkedCheckoutMain(%s) = %q; a bare family has no main checkout", main, got)
	}

	// The non-bare control: a linked worktree of an ordinary checkout still
	// names that checkout.
	linked := addWorktree(t, seed, filepath.Join(root, "linked"), "-b", "feature")
	if got := LinkedCheckoutMain(linked); !samePath(got, seed) {
		t.Fatalf("LinkedCheckoutMain(%s) = %q, want %q", linked, got, seed)
	}
}
