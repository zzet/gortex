//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestContractCoreImpactEdgesPreserveIncomingAndDispatchPrefixes(t *testing.T) {
	store := openContractCoreCapStore(t)
	var edges []*graph.Edge
	for i := range 60 {
		edges = append(edges,
			&graph.Edge{From: "hidden", To: "seed", Kind: graph.EdgeCalls, Line: i + 1, Meta: map[string]any{"via": "spring.Bean"}},
			&graph.Edge{From: "seed", To: "ordinary", Kind: graph.EdgeCalls, Line: i + 1},
		)
	}
	edges = append(edges,
		&graph.Edge{From: "contract", To: "seed", Kind: graph.EdgeCalls},
		&graph.Edge{From: "caller", To: "seed", Kind: graph.EdgeCalls, Confidence: .75},
		&graph.Edge{From: "seed", To: "contract", Kind: graph.EdgeImplements},
		&graph.Edge{From: "seed", To: "hidden", Kind: graph.EdgeImplements, Meta: map[string]any{"via": "spring.Bean"}},
		&graph.Edge{From: "seed", To: "iface::Method", Kind: graph.EdgeImplements},
		&graph.Edge{From: "seed", To: "base::Other", Kind: graph.EdgeOverrides},
		&graph.Edge{From: "param", To: "contract", Kind: graph.EdgeParamOf},
		&graph.Edge{From: "param", To: "seed", Kind: graph.EdgeParamOf},
	)
	store.AddBatch([]*graph.Node{
		{ID: "seed", Name: "Seed", Kind: graph.KindMethod},
		{ID: "caller", Name: "Caller", Kind: graph.KindFunction},
		{ID: "param", Name: "p", Kind: graph.KindParam},
		{ID: "contract", Name: "Contract", Kind: graph.KindContract},
	}, edges)
	srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil)
	installContractCoreKindTestRuntime(t, srv)
	reader := srv.readerFor(t.Context())
	q := graph.ImpactEdgeQuery{Limit: 1, ScanLimit: 5000, Accept: func(k graph.EdgeKind) bool { return k == graph.EdgeCalls }}
	incoming, err := graph.ReadImpactEdges(t.Context(), reader, []string{"seed"}, q)
	require.NoError(t, err)
	require.False(t, incoming.Truncated)
	require.Equal(t, 63, incoming.Scanned)
	require.Len(t, incoming.Rows["seed"], 1)
	require.Equal(t, "caller", incoming.Rows["seed"][0].From)
	require.Equal(t, .75, incoming.Rows["seed"][0].Confidence)
	q.Outgoing = true
	q.Accept = func(k graph.EdgeKind) bool { return k == graph.EdgeImplements || k == graph.EdgeOverrides }
	dispatch, err := graph.ReadImpactEdges(t.Context(), reader, []string{"seed"}, q)
	require.NoError(t, err)
	require.True(t, dispatch.Truncated)
	require.Equal(t, 64, dispatch.Scanned)
	require.Len(t, dispatch.Rows["seed"], 1)
	require.Equal(t, "iface::Method", dispatch.Rows["seed"][0].To)
	q.Accept = func(k graph.EdgeKind) bool { return k == graph.EdgeParamOf }
	owners, err := graph.ReadImpactEdges(t.Context(), reader, []string{"param"}, q)
	require.NoError(t, err)
	require.False(t, owners.Truncated)
	require.Equal(t, 2, owners.Scanned)
	require.Len(t, owners.Rows["param"], 1)
	require.Equal(t, "seed", owners.Rows["param"][0].To)

	layer := graph.NewOverlayLayer()
	layer.MarkRemoved("Seed", "seed")
	ctx := WithOverlayView(t.Context(), graph.NewOverlaidView(store, layer))
	masked, err := graph.ReadImpactEdges(ctx, srv.readerFor(ctx), []string{"param"}, q)
	require.NoError(t, err)
	require.False(t, masked.Truncated)
	require.Equal(t, 2, masked.Scanned)
	require.Empty(t, masked.Rows, "neither the removed owner nor the contract owner may leak")
}

func TestContractCoreImpactEdgesRespectBaseRepositoryAndSite(t *testing.T) {
	store := openContractCoreCapStore(t)
	store.AddBatch([]*graph.Node{
		{ID: "seed", Name: "Seed", Kind: graph.KindFunction, RepoPrefix: "repo", FilePath: "repo/seed.go"},
		{ID: "outside", Name: "Outside", Kind: graph.KindFunction, RepoPrefix: "other", FilePath: "other/file.go"},
		{ID: "legacy", Name: "Local", Kind: graph.KindFunction, RepoPrefix: "repo", FilePath: "legacy.go"},
	}, []*graph.Edge{
		{From: "outside", To: "seed", Kind: graph.EdgeCalls, FilePath: "repo/seed.go"},
		{From: "unknown", To: "seed", Kind: graph.EdgeCalls, FilePath: "other/file.go"},
		{From: "unknown", To: "seed", Kind: graph.EdgeCalls, FilePath: "missing.go"},
		{From: "legacy", To: "seed", Kind: graph.EdgeCalls, FilePath: "legacy.go"},
		{From: "legacy", To: "outside", Kind: graph.EdgeCalls, FilePath: "legacy.go"},
	})
	selected := newBaseGraphReader(store, "repo")
	reader := newContractCoreEdges(selected, t.Context(), nil)
	q := graph.ImpactEdgeQuery{Limit: 1, ScanLimit: 100}
	batch, err := graph.ReadImpactEdges(t.Context(), reader, []string{"outside", "seed"}, q)
	require.NoError(t, err)
	require.False(t, batch.Truncated)
	require.Equal(t, 4, batch.Scanned)
	require.Empty(t, batch.Rows["outside"])
	require.Len(t, batch.Rows["seed"], 1)
	require.Equal(t, "legacy", batch.Rows["seed"][0].From)
}

type impactEndpointFailure struct {
	*graph.Graph
	err error
}

func (r impactEndpointFailure) GetNodeIDsByKindsContext(context.Context, []string, []graph.NodeKind) (map[string]struct{}, error) {
	return nil, r.err
}

func TestContractCoreImpactEdgesFailClosedOnClassificationErrorAndCancellation(t *testing.T) {
	g := graph.New()
	g.AddEdge(&graph.Edge{From: "caller", To: "seed", Kind: graph.EdgeCalls})
	failure := errors.New("endpoint membership failed")
	reader := newContractCoreEdges(impactEndpointFailure{g, failure}, t.Context(), nil)
	q := graph.ImpactEdgeQuery{Limit: 1, ScanLimit: 100}
	batch, err := graph.ReadImpactEdges(t.Context(), reader, []string{"seed"}, q)
	require.ErrorIs(t, err, failure)
	require.True(t, batch.Truncated)
	require.Equal(t, 1, batch.Scanned)
	require.Empty(t, batch.Rows)
	ctx, cancel := context.WithCancel(t.Context())
	bound := graph.BindReadContext(reader, ctx)
	cancel()
	batch, err = graph.ReadImpactEdges(t.Context(), bound, []string{"seed"}, q)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, batch.Truncated)
	require.Zero(t, batch.Scanned)
}
