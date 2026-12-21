package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// blockedGit puts a git ahead of the real one on PATH that waits until the
// test ends, so an answer_deadline always fires before git returns.
func blockedGit(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the blocked git stand-in is a shell script")
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	bin := t.TempDir()
	release := filepath.Join(bin, "release")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"),
		[]byte("#!/bin/sh\nwhile [ ! -e '"+release+"' ]; do sleep 0.05; done\nexec '"+realGit+"' \"$@\"\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o644) })
}
