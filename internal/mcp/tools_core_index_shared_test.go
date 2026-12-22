package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// setupMiniRepo creates a temp directory with a single Go file and returns
// the absolute path. Shared by tests that need a small real repo to index.
func setupMiniRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte("package main\n\nfunc Hello() {}\n"),
		0o644,
	))
	return dir
}
