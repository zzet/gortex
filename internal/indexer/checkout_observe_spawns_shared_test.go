package indexer

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// countingGit puts a `git` first on PATH that records every invocation's
// argv, one NUL-separated line per process, and then runs the real Git.
type countingGit struct {
	log string
}

func installCountingGit(t testing.TB) *countingGit {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the counting git shim is a shell script")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "argv.log")
	// Restore PATH so a Git wrapper searching for the real binary cannot re-enter the counter.
	script := fmt.Sprintf("#!/bin/sh\nexport PATH=${PATH#*:}\nfor a in \"$@\"; do printf '%%s\\0' \"$a\"; done >> %q\nprintf '\\n' >> %q\nexec %q \"$@\"\n", log, log, real)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &countingGit{log: log}
}

// reset forgets every invocation recorded so far.
func (g *countingGit) reset(t testing.TB) {
	t.Helper()
	if err := os.WriteFile(g.log, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// spawns returns the recorded invocations whose subcommand is one of subs.
func (g *countingGit) spawns(t testing.TB, subs ...string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(g.log)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		args := strings.Split(strings.TrimSuffix(string(line), "\x00"), "\x00")
		sub := gitSubcommand(args)
		for _, want := range subs {
			if sub == want {
				out = append(out, args)
				break
			}
		}
	}
	return out
}

// gitSubcommand skips Git's global options the way gitcmd builds them.
func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--config-env", "--super-prefix":
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-") {
			continue
		}
		return args[i]
	}
	return ""
}
