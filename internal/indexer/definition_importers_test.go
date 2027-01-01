//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// A decorator has a node in the results of every file that uses it. Taken for a definition of the
// file, each newly used one would send the save to everything that imports the file.
func TestPythonDefinitionsLeavesDecoratorsOut(t *testing.T) {
	class := &graph.Node{ID: "r/app.py::C", Name: "C", Kind: graph.KindType, FilePath: "r/app.py"}
	decorator := &graph.Node{ID: "annotation::python::implementer", Name: "implementer", Kind: graph.KindType, FilePath: "r/app.py"}
	require.Equal(t, map[pythonDefinition]*graph.Node{{name: "C"}: class},
		pythonDefinitions([]*graph.Node{class, decorator}))
}

// Only files whose source may use the added name are worth another read.
func TestAttributeLinesMayName(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "use.py"),
		[]byte("import app\napp.gone()\napp.C()\n(app\n    .C)()\nbuild(\n"), 0o600))
	idx := New(graph.New(), nil, config.Default().Index, nil)
	t.Cleanup(idx.Close)
	idx.rootPath = dir
	lines := attributeLines{idx: idx}
	for line, want := range map[int]bool{2: false, 3: true, 4: true, 6: true, 99: true, 0: true} {
		require.Equal(t, want, lines.mayName(&graph.Edge{FilePath: "use.py", Line: line}, "C"), "line %d", line)
	}
	require.True(t, lines.mayName(&graph.Edge{FilePath: "deleted.py", Line: 1}, "C"))
}
