package store_sqlite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestPurgeRepoWithoutNodesAdvancesEdgeRevision(t *testing.T) {
	for _, mode := range []string{"purge", "restubs"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := openTempStore(t)
			const source = "removed/unresolved::*.Value"
			const target = "removed/nested/use.go::Use"
			_, generation := beginGenerationEvictionHandle(t, store, 1)
			store.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, RepoPrefix: "removed/nested", FilePath: "removed/nested/use.go"})
			store.AddEdge(&graph.Edge{From: source, To: target, Kind: graph.EdgeArgOf, FilePath: "removed/input.go", Line: 5})
			store.AddEdge(&graph.Edge{From: "removed/nested/unresolved::*.Value", To: target, Kind: graph.EdgeArgOf, FilePath: "removed/nested/use.go", Line: 5})
			require.Len(t, store.GetInEdges(target), 2)
			generation.AddEdge(&graph.Edge{From: source, To: target, Kind: graph.EdgeValueFlow, FilePath: "removed/input.go", Line: 5})
			require.Len(t, generation.GetOutEdges(source), 1)
			buildMinimalAnalysisGeneration(t, store.ViewScopedAnalysis(), "removed/nested", 0, true)
			require.Equal(t, 1, activeAnalysisPointers(t, store, 0))
			revision := store.EdgeMutationRevision()

			if mode == "purge" {
				require.NoError(t, store.PurgeRepo("removed"))
			} else {
				witness, err := store.PayloadInputRevisionContext(t.Context())
				require.NoError(t, err)
				committed, err := store.PurgeRepoWithRestubsContext(t.Context(), "removed", witness, nil)
				require.NoError(t, err)
				require.True(t, committed)
			}
			assert.Empty(t, store.GetOutEdges(source))
			assert.Empty(t, generation.GetOutEdges(source))
			assert.Len(t, store.GetInEdges(target), 1, "the nested repository's edge must survive")
			assert.NotNil(t, store.GetNode(target))
			assert.Greater(t, store.EdgeMutationRevision(), revision, "edge-only deletion must invalidate edge snapshots")
			assert.Zero(t, activeAnalysisPointers(t, store, 0), "edge-only deletion must invalidate persisted analysis")
		})
	}
}
