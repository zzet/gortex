package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func indexMarkdownFiles(t *testing.T, repoPrefix string, files map[string]string) (graph.Store, *Indexer, string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	g := newSqliteGraph(t)
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	if repoPrefix != "" {
		idx.SetRepoPrefix(repoPrefix)
	}
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	return g, idx, dir
}

func markdownImportTargets(g graph.Store, from string) map[string]bool {
	out := map[string]bool{}
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeImports {
			out[e.To] = true
		}
	}
	return out
}
