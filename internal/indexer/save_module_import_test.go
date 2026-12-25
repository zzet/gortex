//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A save of a Python file must attribute its standard-library and
// third-party imports to module nodes, with their EdgeDependsOnModule
// edges, as a fresh index does.
func TestSaveAttributesPythonModuleImports(t *testing.T) {
	const app = "import os\nimport requests\n\n\ndef run():\n    return os.getcwd(), requests\n"
	root := t.TempDir()
	path := filepath.Join(root, "app.py")
	require.NoError(t, os.WriteFile(path, []byte(app), 0o600))
	index := func() (*Indexer, graph.Store) {
		reg := parser.NewRegistry()
		reg.Register(languages.NewPythonExtractor())
		g := graph.New()
		idx := New(g, reg, config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("repo")
		_, err := idx.Index(root)
		require.NoError(t, err)
		idx.ResolveAll()
		return idx, g
	}
	idx, saved := index()
	require.NoError(t, os.WriteFile(path, []byte("# edited\n"+app), 0o600))
	require.NoError(t, idx.IndexFile(path))
	_, fresh := index()

	want := moduleEdges(fresh, "repo/app.py")
	require.Equal(t, []string{
		"depends_on_module module::pypi:requests",
		"depends_on_module module::python:stdlib::os",
		"imports module::pypi:requests",
		"imports module::python:stdlib::os",
	}, want)
	require.Equal(t, want, moduleEdges(saved, "repo/app.py"))
}

func moduleEdges(g graph.Store, file string) []string {
	var out []string
	for _, e := range g.GetOutEdges(file) {
		if e.Kind == graph.EdgeImports || e.Kind == graph.EdgeDependsOnModule {
			out = append(out, string(e.Kind)+" "+e.To)
		}
	}
	sort.Strings(out)
	return out
}
