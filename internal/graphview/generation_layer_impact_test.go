package graphview

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestReadImpactEdgesPersistedLayerSharesBudgetAndReplacesBase(t *testing.T) {
	base := openTestStore(t)
	const impl = "edit.go::Impl"
	base.AddBatch(nil, []*graph.Edge{
		{From: impl, To: "old.go::Interface", Kind: graph.EdgeImplements, FilePath: "edit.go"},
		{From: impl, To: "gone.go::Interface", Kind: graph.EdgeImplements, FilePath: "client.go"},
		{From: impl, To: "other.go::Interface", Kind: graph.EdgeImplements, FilePath: "client.go"},
	})
	layer := newGenerationLayerBuilder(t)
	layer.MarkFile("edit.go", false)
	layer.MarkFile("gone.go", true)
	layer.AddNode("edit.go", &graph.Node{ID: impl, Kind: graph.KindMethod, Name: "Impl", FilePath: "edit.go"})
	layer.AddEdge(&graph.Edge{From: impl, To: "new.go::Interface", Kind: graph.EdgeImplements, FilePath: "edit.go"})
	view := graph.NewOverlaidViewWithLayer(base, layer.Freeze())
	q := graph.ImpactEdgeQuery{Outgoing: true, Limit: 2, ScanLimit: 10}
	batch, err := graph.ReadImpactEdges(t.Context(), view, []string{impl}, q)
	require.NoError(t, err)
	require.False(t, batch.Truncated)
	require.Equal(t, 4, batch.Scanned)
	require.Len(t, batch.Rows[impl], 2)
	require.Equal(t, "other.go::Interface", batch.Rows[impl][0].To)
	require.Equal(t, "new.go::Interface", batch.Rows[impl][1].To)
	q.ScanLimit = 2
	batch, err = graph.ReadImpactEdges(t.Context(), view, []string{impl}, q)
	require.NoError(t, err)
	require.True(t, batch.Truncated)
	require.Equal(t, 2, batch.Scanned)
	require.Len(t, batch.Rows[impl], 1)
	require.Equal(t, "new.go::Interface", batch.Rows[impl][0].To)
}
