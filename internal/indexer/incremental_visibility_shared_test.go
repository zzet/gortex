package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

const csVisCrate = `namespace W {
    public class Crate {}
}
`

func newCSVisIndexer(t *testing.T, dir string) (graph.Store, *Indexer) {
	t.Helper()
	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewCSharpExtractor())
	idx := New(g, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)
	return g, idx
}
