package store_sqlite_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestReplaceModuleVersionRequiresCompleteFrontier(t *testing.T) {
	db := openTestStore(t)
	old := &graph.Node{ID: "module::npm:a@1", Kind: graph.KindModule, Name: "a", FilePath: "package.json"}
	next := *old
	next.ID = "module::npm:a@2"
	edges := []*graph.Edge{
		{From: old.FilePath, To: old.ID, Kind: graph.EdgeDependsOnModule, FilePath: old.FilePath},
		{From: "app.ts::import::a", To: old.ID, Kind: graph.EdgeDependsOnModule, FilePath: "app.ts"},
	}
	db.AddBatch([]*graph.Node{old}, edges)
	var moves []graph.EdgeReindex
	for _, edge := range edges {
		moved := *edge
		moved.To = next.ID
		moves = append(moves, graph.EdgeReindex{Edge: &moved, OldFrom: edge.From, OldTo: old.ID})
	}
	require.Error(t, db.ReplaceModuleVersion(old.ID, &next, moves[:1]))
	require.NotNil(t, db.GetNode(old.ID))
	require.Nil(t, db.GetNode(next.ID))
	require.Len(t, db.GetInEdges(old.ID), 2)
	require.Empty(t, db.GetInEdges(next.ID))
	require.NoError(t, db.ReplaceModuleVersion(old.ID, &next, moves))
	require.Nil(t, db.GetNode(old.ID))
	require.NotNil(t, db.GetNode(next.ID))
	require.Empty(t, db.GetInEdges(old.ID))
	require.Len(t, db.GetInEdges(next.ID), 2)
}
