package indexer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// familyTestGit pins git's environment (no user or system config, a fixed
// identity) for the fixtures below and the code under test alike.
func familyTestGit(t *testing.T) func(dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "gortex test")
	t.Setenv("GIT_AUTHOR_EMAIL", "gortex@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "gortex test")
	t.Setenv("GIT_COMMITTER_EMAIL", "gortex@example.invalid")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	return func(dir string, args ...string) {
		t.Helper()
		full := args
		if dir != "" {
			full = append([]string{"-C", dir}, args...)
		}
		out, err := exec.Command("git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// familyTestRepo creates a repository at dir on branch main whose single
// commit holds files.
func familyTestRepo(t *testing.T, git func(string, ...string), dir string, files map[string]string) string {
	t.Helper()
	git("", "init", "-q", "-b", "main", "--", dir)
	for rel, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(dir, "add", "-A")
	git(dir, "commit", "-q", "-m", "seed")
	return dir
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
