package mcp

import (
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

func decodePRReviewFull(t *testing.T, res *mcplib.CallToolResult) prReviewContext {
	t.Helper()
	require.False(t, res.IsError, "pr_review_context failed: %s", toolText(res))
	var out prReviewContext
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out), toolText(res))
	return out
}

func indexSingleRepoServer(t *testing.T, dir string, cfg config.IndexConfig) (*Server, *graph.Graph, *indexer.Indexer) {
	t.Helper()
	g := graph.New()
	idx := indexer.New(g, testRegistry(), cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	return srv, g, idx
}
