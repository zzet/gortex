//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type workspaceDeadCodeSpy struct {
	*store_sqlite.Store
	foreign *bool
}

func (r *workspaceDeadCodeSpy) BindReadContext(ctx context.Context) graph.Reader {
	return &workspaceDeadCodeSpy{Store: r.WithReadContext(ctx), foreign: r.foreign}
}
func (r *workspaceDeadCodeSpy) DeadCodeCandidatesInReposFiltered(k []graph.NodeKind, in map[graph.NodeKind][]graph.EdgeKind, repos []string, filter graph.OutlineEdgeFilter) ([]*graph.Node, error) {
	nodes, err := r.Store.DeadCodeCandidatesInReposFiltered(k, in, repos, filter)
	for _, n := range nodes {
		if n.WorkspaceID == "foreign" {
			*r.foreign = true
		}
	}
	return nodes, err
}
func TestDeadCodeWorkspaceFiltersBeforeCandidateAdjacency(t *testing.T) {
	s, store := outlineFixture(t)
	store.AddBatch([]*graph.Node{
		{ID: "own-private", Name: "privateOwn", Kind: graph.KindFunction, RepoPrefix: "stale-owner", WorkspaceID: "ws", FilePath: "own.go", Language: "go"},
		{ID: "foreign-private", Name: "privateForeign", Kind: graph.KindMethod, RepoPrefix: "foreign", WorkspaceID: "foreign", FilePath: "foreign.go", Language: "go"},
	}, nil)
	foreign := false
	reader := newContractCoreEdges(&workspaceDeadCodeSpy{Store: store, foreign: &foreign}, t.Context(), nil)
	ctx := outlineBoundContext(s, "workspace-only", "ws", nil)
	ctx = withRequestView(ctx, &requestView{reader: reader})
	result, err := s.handleFindDeadCode(ctx, makeReq("find_dead_code", map[string]any{"format": "json"}))
	require.NoError(t, err)
	require.Contains(t, toolResultText(result), "own-private", "registry-independent workspace metadata remains authoritative")
	require.NotContains(t, toolResultText(result), "foreign-private")
	require.False(t, foreign, "foreign candidates must be excluded before the method adjacency pass, not only from final output")
}

func (r *workspaceDeadCodeSpy) DeadCodeCandidatesInScopeFiltered(k []graph.NodeKind, in map[graph.NodeKind][]graph.EdgeKind, repos []string, scope graph.NodeScope, filter graph.OutlineEdgeFilter, exclude graph.DeadCodeCandidateExclusions) ([]*graph.Node, error) {
	nodes, err := r.Store.DeadCodeCandidatesInScopeFiltered(k, in, repos, scope, filter, exclude)
	for _, n := range nodes {
		if n.WorkspaceID == "foreign" {
			*r.foreign = true
		}
	}
	return nodes, err
}

type deadCodeReadBindingProbe struct {
	*store_sqlite.Store
	background *[]bool
}

func (r *deadCodeReadBindingProbe) BindReadContext(ctx context.Context) graph.Reader {
	*r.background = append(*r.background, graph.BackgroundReadPoolRequested(ctx))
	return &deadCodeReadBindingProbe{Store: r.WithReadContext(ctx), background: r.background}
}

func TestAnalyzeDeadCodeBindsSelectedReaderToBackgroundPool(t *testing.T) {
	s, store := outlineFixture(t)
	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "base-only", Name: "privateBase", Kind: graph.KindFunction, RepoPrefix: "a", WorkspaceID: "ws", FilePath: "a/base.go", Language: "go"},
	}, nil))
	selected := store.AtGeneration(4)
	require.NoError(t, selected.AddBatchChecked([]*graph.Node{
		{ID: "selected-only", Name: "privateSelected", Kind: graph.KindFunction, RepoPrefix: "a", WorkspaceID: "ws", FilePath: "a/selected.go", Language: "go"},
		{ID: "foreign-only", Name: "privateForeign", Kind: graph.KindFunction, RepoPrefix: "c", WorkspaceID: "foreign", FilePath: "c/foreign.go", Language: "go"},
	}, nil))
	var background []bool
	probe := &deadCodeReadBindingProbe{Store: selected, background: &background}
	ctx := outlineBoundContext(s, "dead-code-pool", "ws", nil)
	ctx = withRequestView(ctx, &requestView{reader: newContractCoreEdges(probe, ctx, nil)})

	t.Run("live analyzer", func(t *testing.T) {
		result, err := s.handleAnalyze(ctx, makeReq("analyze", map[string]any{"kind": "dead_code", "format": "json"}))
		require.NoError(t, err)
		require.False(t, result.IsError)
		output := toolResultText(result)
		require.Contains(t, output, "selected-only")
		require.NotContains(t, output, "base-only")
		require.NotContains(t, output, "foreign-only")
		require.Equal(t, []bool{false, true}, background, "analyze binds the request reader, then the live dead-code walk binds it to the background pool")
	})

	t.Run("ordinary caller", func(t *testing.T) {
		background = nil
		nodes := s.scopedNodesByKinds(ctx, []graph.NodeKind{graph.KindFunction})
		require.Len(t, nodes, 1)
		require.Equal(t, "selected-only", nodes[0].ID)
		require.Equal(t, []bool{false}, background)
	})
}
