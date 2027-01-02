package store_sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A pass that binds a merged open call outside the resolver's split leaves
// no list on the stored row (#3018), through the batch and the single-edge
// reindex.
func TestSQLiteReindexDropsCoReceiversOnBind(t *testing.T) {
	for _, batch := range []bool{true, false} {
		store, err := Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })

		edge := &graph.Edge{
			From: "repo/caller.go::Caller", To: "unresolved::*.Size",
			Kind: graph.EdgeCalls, FilePath: "repo/caller.go", Line: 17,
			Meta: map[string]any{"receiver_type": "A", graph.CoReceiversMeta: []map[string]any{{"receiver_type": "B"}}},
		}
		store.AddBatch([]*graph.Node{{
			ID: edge.From, Kind: graph.KindFunction, Name: "Caller",
			FilePath: edge.FilePath, RepoPrefix: "repo",
		}}, []*graph.Edge{edge})

		oldTo := edge.To
		edge.To = "repo/a.go::A.Size"
		if batch {
			store.ReindexEdges([]graph.EdgeReindex{{Edge: edge, OldTo: oldTo}})
		} else {
			store.ReindexEdge(edge, oldTo)
		}

		out := store.GetOutEdges(edge.From)
		require.Len(t, out, 1)
		require.Equal(t, "repo/a.go::A.Size", out[0].To)
		require.Equal(t, "A", out[0].Meta["receiver_type"])
		require.NotContains(t, out[0].Meta, graph.CoReceiversMeta)
	}
}
