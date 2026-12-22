package indexer

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func newExtractSourceTestIndexer(t *testing.T, cfg config.IndexConfig) *Indexer {
	t.Helper()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := New(graph.New(), registry, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	return idx
}
