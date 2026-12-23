package mcp

import (
	"os/exec"
	"testing"
)

// initGitRepo creates a repository at root and commits the named paths.
func initGitRepo(t *testing.T, root string, commit ...string) {
	t.Helper()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init")
	if len(commit) == 0 {
		return
	}
	// `git add` takes pathspecs, so a name starting with ':' has to be spelled
	// literally — the same reason the classifier prefixes its own ls-files
	// arguments.
	args := []string{"add", "--"}
	for _, path := range commit {
		args = append(args, ":(literal)"+path)
	}
	runGit(args...)
	runGit("-c", "user.name=Gortex", "-c", "user.email=gortex@example.com", "commit", "-m", "initial")
}
