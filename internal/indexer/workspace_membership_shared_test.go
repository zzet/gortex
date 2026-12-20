package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeWorkspaceFile materialises a manifest under dir at a
// repo-relative slash path, creating intermediate directories — the
// shared writeFile helper expects an already-existing parent dir.
func writeWorkspaceFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
	writeFile(t, abs, content)
}
