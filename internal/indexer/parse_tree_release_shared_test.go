package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func newParseTreeReleaseIndexer(t *testing.T, dir string) *Indexer {
	t.Helper()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	cfg := config.Default()
	cfg.Index.Workers = 1
	idx := New(graph.New(), registry, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return idx
}

// preparedTree returns the live ParseTree the prepared extraction for
// path is holding, failing the test if there is not exactly one.
func preparedTree(t *testing.T, idx *Indexer, path string) *parser.ParseTree {
	t.Helper()
	abs, err := filepath.Abs(path)
	require.NoError(t, err)
	idx.preparedMu.Lock()
	defer idx.preparedMu.Unlock()
	entry := idx.prepared[abs]
	require.NotNil(t, entry, "expected a prepared extraction for %s", path)
	require.NotNil(t, entry.result, "prepared extraction has no result")
	require.NotNil(t, entry.result.Tree, "Go extraction should carry a parse tree")
	require.NotNil(t, entry.result.Tree.Tree(), "parse tree should still be live")
	return entry.result.Tree
}
