package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// gitDiffOf returns the `git diff` between two versions of one file.
func gitDiffOf(t *testing.T, rel, pre, post string) string {
	t.Helper()
	dir := initReviewDiffGitRepo(t, map[string]string{rel: pre})
	require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(post), 0o644))
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "diff", "--unified=3")
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	require.NotEmpty(t, out)
	return string(out)
}
