package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// driftContractFile rewrites a primary census file's bytes on disk without
// reindexing it: its metadata row keeps describing the old bytes, the state
// an inert save left behind before it kept that row current.
func driftContractFile(t *testing.T, f *contractJobFixture, name, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.root, name), []byte(text), 0o600))
}
