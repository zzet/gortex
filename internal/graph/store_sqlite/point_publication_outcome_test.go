package store_sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestSQLitePointPublicationRequiresCommittedTargetRow(t *testing.T) {
	for _, ingest := range []string{"0", "1"} {
		t.Run(ingest, func(t *testing.T) {
			t.Setenv("GORTEX_SQLITE_JSONB_INGEST", ingest)
			const target = "repo/point.go"
			node := graph.Node{ID: target + "::Point", FilePath: target, RepoPrefix: "repo", Kind: graph.KindFunction, Name: "Point"}

			t.Run("committed_and_identical", func(t *testing.T) {
				store := openReindexReceiptTestStore(t)
				require.True(t, store.AddBatchObserved([]*graph.Node{&node}, nil, target))
				require.Equal(t, target, store.GetNode(node.ID).FilePath)
				require.False(t, store.AddBatchObserved([]*graph.Node{&node}, nil, target))
			})

			t.Run("unchanged_target_changed_foreign_same_id", func(t *testing.T) {
				store := openReindexReceiptTestStore(t)
				require.NoError(t, store.AddBatchChecked([]*graph.Node{&node}, nil))
				foreign := node
				foreign.FilePath = "repo/foreign.go"
				observed := store.AddBatchObserved([]*graph.Node{&node, &foreign}, nil, target)
				require.Equal(t, foreign.FilePath, store.GetNode(node.ID).FilePath, "only the foreign UPSERT changes the shared identity")
				require.Empty(t, store.GetFileNodes(target))
				require.False(t, observed, "a changed ID alone cannot attribute a target-path write")
			})

			t.Run("target_overwritten_before_commit", func(t *testing.T) {
				store := openReindexReceiptTestStore(t)
				foreign := node
				foreign.FilePath = "repo/foreign.go"
				observed := store.AddBatchObserved([]*graph.Node{&node, &foreign}, nil, target)
				require.Equal(t, foreign.FilePath, store.GetNode(node.ID).FilePath)
				require.Empty(t, store.GetFileNodes(target))
				require.False(t, observed, "an intermediate target row is not a committed target change")
			})

			t.Run("rollback_after_node_upsert", func(t *testing.T) {
				store := openReindexReceiptTestStore(t)
				_, err := store.writerDB.Exec(`CREATE TRIGGER reject_point_edge BEFORE INSERT ON edges
BEGIN SELECT RAISE(ABORT, 'point ownership rollback witness'); END`)
				require.NoError(t, err)
				edge := &graph.Edge{From: node.ID, To: node.ID, Kind: graph.EdgeCalls, FilePath: target, Line: 3}
				require.Panics(t, func() {
					store.AddBatchObserved([]*graph.Node{&node}, []*graph.Edge{edge}, target)
				})
				require.Nil(t, store.GetNode(node.ID), "the successful node statement must roll back with the edge statement")
				require.Empty(t, store.GetFileNodes(target))
			})
		})
	}
}
