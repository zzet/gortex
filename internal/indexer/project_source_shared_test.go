package indexer

import (
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func newProjectionTestIndexer(t *testing.T, g graph.Store, cfg config.IndexConfig) *Indexer {
	t.Helper()
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	cfg.Workers = 1
	idx := New(g, registry, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	return idx
}
