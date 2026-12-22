package store_sqlite

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestReadImpactEdgesSQLiteFilteredPrefixAcrossAnchors(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "filtered.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var edges []*graph.Edge
	for i := range 140 {
		edges = append(edges, &graph.Edge{From: "hidden", To: "z", Kind: graph.EdgeCalls, Line: i + 1, Meta: map[string]any{"via": "spring.Bean"}})
	}
	edges = append(edges,
		&graph.Edge{From: "first", To: "z", Kind: graph.EdgeCalls, Line: 141, Confidence: .75, ConfidenceLabel: "INFERRED", Origin: graph.OriginLSPResolved},
		&graph.Edge{From: "second", To: "z", Kind: graph.EdgeReferences},
		&graph.Edge{From: "third", To: "a", Kind: graph.EdgeCalls},
	)
	s.AddBatch(nil, edges)
	q := graph.ImpactEdgeQuery{Limit: 2, ScanLimit: 5000, WithMeta: true}
	q = q.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
		visible := rows[:0]
		for _, edge := range rows {
			if edge.Meta["via"] != "spring.Bean" {
				visible = append(visible, edge)
			}
		}
		return visible, ctx.Err()
	})
	read := func() graph.ImpactEdgeBatch {
		batch, err := graph.ReadImpactEdges(t.Context(), s, []string{"z", "a", "z"}, q)
		require.NoError(t, err)
		return batch
	}
	prefix := read()
	require.True(t, prefix.Truncated)
	require.Equal(t, 143, prefix.Scanned)
	require.Len(t, prefix.Rows["z"], 2)
	require.Empty(t, prefix.Rows["a"])
	first := prefix.Rows["z"][0]
	require.Equal(t, "first", first.From)
	require.Equal(t, .75, first.Confidence)
	require.Equal(t, "INFERRED", first.ConfidenceLabel)
	require.Equal(t, graph.OriginLSPResolved, first.Origin)
	require.Equal(t, "second", prefix.Rows["z"][1].From)
	q.Limit = 3
	exact := read()
	require.False(t, exact.Truncated)
	require.Equal(t, 143, exact.Scanned)
	require.Equal(t, prefix.Rows["z"], exact.Rows["z"])
	require.Len(t, exact.Rows["a"], 1)
	require.Equal(t, "third", exact.Rows["a"][0].From)
	q.ScanLimit = 140
	cut := read()
	require.True(t, cut.Truncated)
	require.Equal(t, 140, cut.Scanned)
	require.Empty(t, cut.Rows)
}

func TestReadImpactEdgesSQLiteDispatchPrefixAndCancellation(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "outgoing.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var edges []*graph.Edge
	for i := range 52 {
		edges = append(edges, &graph.Edge{From: "seed", To: "call", Line: i + 1, Kind: graph.EdgeCalls})
	}
	for i := range 50 {
		edges = append(edges, &graph.Edge{From: "seed", To: "iface::Method" + strconv.Itoa(i), Kind: graph.EdgeImplements})
	}
	s.AddBatch(nil, edges)
	q := graph.ImpactEdgeQuery{Limit: 50, ScanLimit: 5000, Outgoing: true, Accept: func(k graph.EdgeKind) bool {
		return k == graph.EdgeImplements || k == graph.EdgeOverrides
	}}
	read := func() graph.ImpactEdgeBatch {
		batch, err := s.ReadImpactEdges(t.Context(), []string{"seed"}, q)
		require.NoError(t, err)
		return batch
	}
	exact := read()
	require.False(t, exact.Truncated)
	require.Equal(t, 102, exact.Scanned)
	require.Len(t, exact.Rows["seed"], 50)
	for i, edge := range exact.Rows["seed"] {
		require.Equal(t, "iface::Method"+strconv.Itoa(i), edge.To)
	}
	s.AddEdge(&graph.Edge{From: "seed", To: "iface::More", Kind: graph.EdgeOverrides})
	s.AddEdge(&graph.Edge{From: "seed", To: "iface::Last", Kind: graph.EdgeOverrides})
	overflow := read()
	require.True(t, overflow.Truncated)
	require.Equal(t, 103, overflow.Scanned, "stop at the first qualifying proof row")
	require.Equal(t, exact.Rows, overflow.Rows)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q.Accept = func(graph.EdgeKind) bool { cancel(); return false }
	partial, err := s.ReadImpactEdges(ctx, []string{"seed"}, q)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, partial.Truncated)
	require.Equal(t, 1, partial.Scanned)
	cancelled, err := s.ReadImpactEdges(ctx, []string{"seed"}, q)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, cancelled.Scanned)
}

func TestReadImpactEdgesSQLiteLightPreservesTypeOrigin(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "type.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.AddEdge(&graph.Edge{From: "p", To: "types.go::T", Kind: graph.EdgeTypedAs, Origin: graph.OriginLSPResolved, Confidence: .8, ConfidenceLabel: "INFERRED"})
	batch, err := s.ReadImpactEdges(t.Context(), []string{"types.go::T"}, graph.ImpactEdgeQuery{Limit: 1, ScanLimit: 10})
	require.NoError(t, err)
	require.False(t, batch.Truncated)
	require.Len(t, batch.Rows["types.go::T"], 1)
	edge := batch.Rows["types.go::T"][0]
	require.Equal(t, graph.OriginLSPResolved, edge.Origin)
	require.Equal(t, .8, edge.Confidence)
	require.Equal(t, "INFERRED", edge.ConfidenceLabel)
}
