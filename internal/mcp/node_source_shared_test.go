package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// shiftTestServerMain inserts two lines above main in the setupTestServer
// fixture without reindexing, moving helper from line 11 to line 13. The old
// range then covers main's closing brace.
func shiftTestServerMain(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "main.go")
	src, err := os.ReadFile(path)
	require.NoError(t, err)
	shifted := strings.Replace(string(src), "func main() {", "// one\n// two\nfunc main() {", 1)
	require.NoError(t, os.WriteFile(path, []byte(shifted), 0o644))
}
