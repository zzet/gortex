package scip

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSCIPFileRejectsOversizedIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.scip")
	require.NoError(t, os.WriteFile(path, []byte("0123456789"), 0644))

	_, err := parseSCIPFileWithin(path, 9)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too large")
	assert.Contains(t, err.Error(), "9")
}

func TestParseSCIPFileAcceptsIndexAtLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.scip")
	require.NoError(t, os.WriteFile(path, []byte("0123456789"), 0644))

	_, err := parseSCIPFileWithin(path, 10)
	// The bytes are not valid JSON or protobuf; what matters is that the size
	// check did not reject the file.
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "too large")
}
