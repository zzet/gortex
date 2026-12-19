//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// TestFindUsages_CommonNameCandidateCountsAndDefaultRows verifies the default
// and expanded paths report the same exact scoped count, and that the default
// count-only path never builds projected candidate rows.
func TestFindUsages_CommonNameCandidateCountsAndDefaultRows(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	for i := range 300 {
		file := fmt.Sprintf("pkg/use%04d.go", i)
		caller := &graph.Node{ID: file + "::Use", Kind: graph.KindFunction, Name: "Use", FilePath: file, StartLine: 1}
		g.AddNode(caller)
		g.AddEdge(&graph.Edge{From: caller.ID, To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: file, Line: 2})
	}
	for i := range 2 {
		file := fmt.Sprintf("pkg/bound%d.go", i)
		caller := &graph.Node{ID: file + "::Bound", Kind: graph.KindFunction, Name: "Bound", FilePath: file, StartLine: 1}
		g.AddNode(caller)
		g.AddEdge(&graph.Edge{
			From: caller.ID, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2,
			Origin: graph.OriginLSPResolved, Confidence: 1,
		})
	}
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)

	def := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
		"id": target, "limit": 0, "max_bytes": 0,
	}))
	expanded := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
		"id": target, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0,
	}))
	assert.EqualValues(t, 300, def["name_only_candidates"])
	assert.EqualValues(t, 300, expanded["name_only_candidates"], "scoped candidate count must be identical across modes")
	defaultEdges := edgeRowsOf(t, def)
	require.Len(t, defaultEdges, 2)
	for _, e := range defaultEdges {
		assert.Nil(t, e["name_only"], "default count-only requests must not build candidate rows")
	}
	expandedEdges := edgeRowsOf(t, expanded)
	require.Len(t, expandedEdges, 202)
	assert.Equal(t, true, expanded["truncated"], "the 200-row candidate cap reports a partial result")
}

// BenchmarkFindUsages_CommonNameCandidates measures the common-name path with
// more than 200 placeholder sites plus a small bound set. Default requests
// count candidates without building rows; explicit text expansion sorts,
// materializes and caps the projected candidate subset.
func BenchmarkFindUsages_CommonNameCandidates(b *testing.B) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	for i := range 1000 {
		file := fmt.Sprintf("pkg/use%04d.go", i)
		caller := &graph.Node{ID: file + "::Use", Kind: graph.KindFunction, Name: "Use", FilePath: file, StartLine: 1}
		g.AddNode(caller)
		g.AddEdge(&graph.Edge{
			From: caller.ID, To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: file, Line: 2,
			Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageAssigned},
		})
	}
	for i := range 2 {
		file := fmt.Sprintf("pkg/bound%d.go", i)
		caller := &graph.Node{ID: file + "::Bound", Kind: graph.KindFunction, Name: "Bound", FilePath: file, StartLine: 1}
		g.AddNode(caller)
		g.AddEdge(&graph.Edge{
			From: caller.ID, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2,
			Origin: graph.OriginLSPResolved, Confidence: 1,
		})
	}
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)

	run := func(args map[string]any) func(*testing.B) {
		return func(b *testing.B) {
			req := mcplib.CallToolRequest{}
			req.Params.Name = "find_usages"
			req.Params.Arguments = args
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				res, err := srv.handleFindUsages(context.Background(), req)
				if err != nil || res.IsError {
					b.Fatalf("find_usages failed: err=%v res=%v", err, res)
				}
			}
		}
	}
	b.Run("default_count_only", run(map[string]any{
		"id": target, "limit": 0, "max_bytes": 0,
	}))
	b.Run("expanded_text_matched", run(map[string]any{
		"id": target, "limit": 0, "max_bytes": 0, "min_tier": graph.OriginTextMatched,
	}))
}
