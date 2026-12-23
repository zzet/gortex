package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// writeUnsafeFixture drops a fixture file under the indexed root and
// registers a KindFile node for it so the AST engine can discover
// and parse the file via buildASTTargets.
func writeUnsafeFixture(t *testing.T, srv *Server, name, lang, src string) string {
	t.Helper()
	dir := fixtureDirInRepo(t, srv)
	abs := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	srv.graph.AddNode(&graph.Node{
		ID: abs, Kind: graph.KindFile, Name: abs,
		FilePath: abs, Language: lang, StartLine: 1, EndLine: 100,
	})
	return abs
}
