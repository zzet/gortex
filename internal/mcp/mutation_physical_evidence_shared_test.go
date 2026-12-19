package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// diskSHA256 hashes the file the way an operator would — an independent read,
// not the buffer the handler happened to keep. Every assertion below compares
// the receipt against this, so a receipt that merely echoes the handler's own
// intent cannot pass.
func diskSHA256(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
