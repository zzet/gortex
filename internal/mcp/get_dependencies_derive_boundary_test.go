//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

type dependenciesBoundaryResp struct {
	Boundaries []graph.EpistemicBoundary `json:"boundaries"`
	LowerBound bool                      `json:"lower_bound"`
}

func getDependenciesBoundaries(t *testing.T, srv *Server, ctx context.Context, id string) dependenciesBoundaryResp {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "get_dependencies"
	req.Params.Arguments = map[string]any{"id": id}
	res, err := srv.handleGetDependencies(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	var resp dependenciesBoundaryResp
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	return resp
}

func deriveBoundaryServer(t *testing.T, edges ...*graph.Edge) (*Server, string) {
	t.Helper()
	base := graph.New()
	const id = "src/lib.rs::S"
	base.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: "S", FilePath: "src/lib.rs"})
	for _, e := range edges {
		base.AddEdge(e)
	}
	eng := query.NewEngine(base)
	eng.SetSearch(search.NewNull())
	return NewServer(eng, base, nil, nil, zap.NewNop(), nil), id
}

func deriveRefMCP(from, to, path string) *graph.Edge {
	return &graph.Edge{From: from, To: to, Kind: graph.EdgeReferences, Origin: graph.OriginASTResolved,
		Meta: map[string]any{"ref_context": "static_access", "via": "derive", "rust_type_path": path}}
}

// get_dependencies must not report derive references as uncertain dynamic
// dispatch, while a genuine unresolved call still flags the floor.
func TestGetDependencies_DeriveReferencesNotDispatchBoundaries(t *testing.T) {
	srv, id := deriveBoundaryServer(t,
		deriveRefMCP("src/lib.rs::S", "unresolved::thiserror::Error", "thiserror::Error"),
		deriveRefMCP("src/lib.rs::S", "unresolved::Debug", "Debug"),
		&graph.Edge{From: "src/lib.rs::S", To: "unresolved::handler", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred},
	)
	resp := getDependenciesBoundaries(t, srv, context.Background(), id)
	require.Len(t, resp.Boundaries, 1, "only the genuine unresolved call is a boundary: %+v", resp.Boundaries)
	require.Equal(t, "handler", resp.Boundaries[0].Target)
	require.Equal(t, graph.BoundaryDynamicDispatch, resp.Boundaries[0].Reason)
	require.True(t, resp.LowerBound)

	only, id := deriveBoundaryServer(t,
		deriveRefMCP("src/lib.rs::S", "unresolved::thiserror::Error", "thiserror::Error"),
		deriveRefMCP("src/lib.rs::S", "unresolved::Debug", "Debug"),
	)
	resp = getDependenciesBoundaries(t, only, context.Background(), id)
	require.Empty(t, resp.Boundaries, "derive references alone are not dispatch boundaries: %+v", resp.Boundaries)
	require.False(t, resp.LowerBound)
}
