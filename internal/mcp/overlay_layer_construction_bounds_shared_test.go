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

func setupOverlayLayerBoundServer(t *testing.T) (*Server, string, string, *overlayLayerTestStore, *overlayLayerTestExtractor) {
	t.Helper()
	dir := t.TempDir()
	targetFile := filepath.Join(dir, "target.go")
	callerFile := filepath.Join(dir, "caller.go")
	require.NoError(t, os.WriteFile(targetFile, []byte("package main\n"), 0o644))
	require.NoError(t, os.WriteFile(callerFile, []byte("package main\n"), 0o644))

	base := graph.New()
	extractor := &overlayLayerTestExtractor{}
	registry := parser.NewRegistry()
	registry.Register(extractor)
	cfg := config.Default()
	idx := indexer.New(base, registry, cfg.Index, zap.NewNop())
	idx.SetRootPath(dir)
	idx.SetRepoPrefix("repo")

	store := &overlayLayerTestStore{Store: base}
	store.fileFn = func(
		context.Context, string, graph.LocalizationNodeScope, int,
	) (graph.BoundedNodeProjection, error) {
		return graph.BoundedNodeProjection{}, nil
	}
	store.nameFn = func(
		context.Context, string, graph.LocalizationNodeScope, int,
	) (graph.BoundedNodeProjection, error) {
		return graph.BoundedNodeProjection{}, nil
	}
	srv := &Server{
		graph:   store,
		indexer: idx,
		engine:  query.NewEngine(store),
		logger:  zap.NewNop(),
	}
	return srv, targetFile, callerFile, store, extractor
}

func overlayRawExtractionResult(filePath string, nodeCount, edgeCount int) *parser.ExtractionResult {
	nodes := make([]*graph.Node, nodeCount)
	if nodeCount > 0 {
		nodes[0] = &graph.Node{
			ID:       filePath + "::node",
			Name:     "node-" + filePath,
			FilePath: filePath,
			Meta:     map[string]any{"file": filePath},
		}
	}
	edges := make([]*graph.Edge, edgeCount)
	if edgeCount > 0 {
		edges[0] = &graph.Edge{
			From: filePath + "::node",
			To:   "external::target",
			Meta: map[string]any{"file": filePath},
		}
	}
	return &parser.ExtractionResult{
		Nodes:       nodes,
		Edges:       edges,
		Tree:        parser.NewParseTree(nil, []byte(filePath), "go"),
		ConstValues: []parser.ConstValue{{NodeID: filePath + "::const", FilePath: filePath, Value: "large-sidecar"}},
	}
}
