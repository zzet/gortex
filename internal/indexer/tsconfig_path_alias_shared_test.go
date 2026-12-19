package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// writeFileMk writes content to path, creating parent directories first.
func writeFileMk(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	writeFile(t, path, content)
}

// callTargetForName returns the EdgeCalls target of the named function in
// the given file, or "" when the call edge is unresolved / absent.
func callTargetForName(t *testing.T, g graph.Store, file, name string) string {
	t.Helper()
	id := fnNodeID(t, g, file, name)
	for _, e := range g.GetOutEdges(id) {
		if e.Kind == graph.EdgeCalls {
			return e.To
		}
	}
	return ""
}
