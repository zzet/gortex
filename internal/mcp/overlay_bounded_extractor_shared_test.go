package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"
)

func setupOverlayExtractorServer(
	t *testing.T,
	ext parser.Extractor,
) (*Server, string, string, *overlayLayerTestStore) {
	t.Helper()
	dir := t.TempDir()
	extension := ".go"
	if extensions := ext.Extensions(); len(extensions) > 0 {
		extension = extensions[0]
	}
	targetFile := filepath.Join(dir, "target"+extension)
	callerFile := filepath.Join(dir, "caller"+extension)
	require.NoError(t, os.WriteFile(targetFile, []byte("overlay"), 0o644))
	require.NoError(t, os.WriteFile(callerFile, []byte("overlay"), 0o644))

	base := graph.New()
	registry := parser.NewRegistry()
	registry.Register(ext)
	cfg := config.Default()
	idx := indexer.New(base, registry, cfg.Index, zap.NewNop())
	idx.SetRootPath(dir)
	idx.SetRepoPrefix("repo")

	store := &overlayLayerTestStore{Store: base}
	store.fileFn = func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error) {
		return graph.BoundedNodeProjection{}, nil
	}
	store.nameFn = func(context.Context, string, graph.LocalizationNodeScope, int) (graph.BoundedNodeProjection, error) {
		return graph.BoundedNodeProjection{}, nil
	}
	server := &Server{
		graph:   store,
		indexer: idx,
		engine:  query.NewEngine(store),
		logger:  zap.NewNop(),
	}
	return server, targetFile, callerFile, store
}
