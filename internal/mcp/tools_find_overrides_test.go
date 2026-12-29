//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestFindOverrides_ParentsHonorsMinTier(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.graph.AddNode(&graph.Node{ID: "c.go::ChildM", Name: "ChildM", Kind: graph.KindMethod, FilePath: "c.go"})
	srv.graph.AddNode(&graph.Node{ID: "p1.go::PM", Name: "PM", Kind: graph.KindMethod, FilePath: "p1.go"})
	srv.graph.AddNode(&graph.Node{ID: "p2.go::PM", Name: "PM", Kind: graph.KindMethod, FilePath: "p2.go"})
	srv.graph.AddEdge(&graph.Edge{From: "c.go::ChildM", To: "p1.go::PM", Kind: graph.EdgeOverrides, Origin: graph.OriginLSPDispatch})
	srv.graph.AddEdge(&graph.Edge{From: "c.go::ChildM", To: "p2.go::PM", Kind: graph.EdgeOverrides, Origin: graph.OriginASTInferred})

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"id":        "c.go::ChildM",
		"direction": "parents",
		"min_tier":  graph.OriginLSPDispatch,
	}
	res, err := srv.handleFindOverrides(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, toolText(res))
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolText(res)), &out))
	require.Equal(t, float64(1), out["total"], "min_tier must filter parent overrides too")
	overrides, _ := out["overrides"].([]any)
	require.Len(t, overrides, 1)
	require.Equal(t, "p1.go::PM", overrides[0].(map[string]any)["id"])
}
