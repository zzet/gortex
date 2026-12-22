package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func absRootForTest(t *testing.T, root string) string {
	t.Helper()
	abs, err := filepath.Abs(root)
	require.NoError(t, err)
	return abs
}
