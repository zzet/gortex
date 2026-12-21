package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// realpath resolves symlinks so macOS's /var → /private/var aliasing
// does not break a path comparison.
func realpath(t *testing.T, p string) string {
	t.Helper()
	abs, err := filepath.Abs(p)
	require.NoError(t, err)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}
