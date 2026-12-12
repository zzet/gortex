package store_sqlite

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func seedLargeBaseDrainFixture(t *testing.T, extraNodes int) (*Store, [][]graph.EdgeReindex, string) {
	t.Helper()
	s, plan := untrackContextFixture(t)
	nodes := make([]*graph.Node, 0, extraNodes+2)
	edges := make([]*graph.Edge, 0, extraNodes)
	nodes = append(nodes,
		&graph.Node{ID: "provider/lib.go", Name: "lib.go", RepoPrefix: "provider", FilePath: "provider/lib.go", Language: "go", Kind: graph.KindFile},
		&graph.Node{ID: "provider/extra.go", Name: "extra.go", RepoPrefix: "provider", FilePath: "provider/extra.go", Language: "go", Kind: graph.KindFile},
	)
	for i := 0; i < extraNodes; i++ {
		id := fmt.Sprintf("provider/pkg_%04d.go::Fn%04d", i/20, i)
		nodes = append(nodes, &graph.Node{
			ID:         id,
			Name:       fmt.Sprintf("Fn%04d", i),
			RepoPrefix: "provider",
			FilePath:   fmt.Sprintf("provider/pkg_%04d.go", i/20),
			Language:   "go",
			Kind:       graph.KindFunction,
		})
		if i > 0 {
			edges = append(edges, &graph.Edge{
				From:     nodes[len(nodes)-2].ID,
				To:       id,
				Kind:     graph.EdgeCalls,
				FilePath: nodes[len(nodes)-2].FilePath,
				Line:     10 + i,
			})
		}
	}
	require.NoError(t, s.AddBatchChecked(nodes, edges))
	lateTarget := nodes[len(nodes)-1].ID
	return s, plan, lateTarget
}

func TestDrainUnreferencedBaseRepoRowsYieldsToConcurrentWrites(t *testing.T) {
	s, plan, _ := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize*2+250)

	var edgeChunks, nodeChunks int
	var interleavedErr error
	const interleavedID = "consumer/app.go::WrittenBetweenChunks"
	restore := SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		switch phase {
		case "outgoing_edges":
			edgeChunks++
		case "unreferenced_nodes":
			nodeChunks++
			if nodeChunks == 1 {
				// Must succeed without deadlocking: writeMu is released between chunks.
				interleavedErr = s.AddBatchChecked([]*graph.Node{{
					ID:         interleavedID,
					Name:       "WrittenBetweenChunks",
					RepoPrefix: "consumer",
					FilePath:   "consumer/app.go",
					Kind:       graph.KindFunction,
				}}, nil)
			}
		}
	})
	t.Cleanup(restore)

	require.NoError(t, s.DrainUnreferencedBaseRepoRowsContext(t.Context(), "provider"))
	require.NoError(t, interleavedErr)
	require.GreaterOrEqual(t, edgeChunks, 3, "expected outgoing-edge drain to split into chunks")
	require.GreaterOrEqual(t, nodeChunks, 3, "expected node drain to split into chunks")

	// Unreferenced nodes are gone, while the referenced provider target and one
	// .go file sentinel survive intact for the atomic restub + purge cut.
	remaining := s.GetRepoNodes("provider")
	require.Len(t, remaining, 2, "only the referenced node and one file sentinel should remain")
	require.NotNil(t, s.GetNode(untrackBoundaryProvider))
	files, err := s.RepoFilePathsContext(t.Context(), "provider", "", []string{"go"}, nil)
	require.NoError(t, err)
	require.Len(t, files, 1, "one .go file sentinel must survive for restub planning")
	calls := s.GetOutEdges(untrackBoundaryCaller)
	require.Len(t, calls, 1)
	require.Equal(t, untrackBoundaryProvider, calls[0].To, "drain must not alter cross-repo incoming edges")

	// Final atomic PurgeRepoWithRestubsContext restubs and removes the tiny tail.
	rev, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	committed, err := s.PurgeRepoWithRestubsContext(t.Context(), "provider", rev, plan)
	require.NoError(t, err)
	require.True(t, committed)
	require.Empty(t, s.GetRepoNodes("provider"))
	require.NotNil(t, s.GetNode(interleavedID))
	calls = s.GetOutEdges(untrackBoundaryCaller)
	require.Len(t, calls, 1)
	require.Equal(t, untrackBoundaryStub, calls[0].To)
}

func TestDrainUnreferencedBaseRepoRowsPreservesLateIncomingEdge(t *testing.T) {
	s, _, lateTarget := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize*2+250)

	// Simulate an edit in a healthy repository that adds a cross-repo edge
	// pointing at a provider node in a later chunk while the drain is running.
	var injected bool
	var injectErr error
	restore := SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		if phase == "unreferenced_nodes" && !injected {
			injected = true
			injectErr = s.AddBatchChecked(nil, []*graph.Edge{{
				From:      untrackBoundarySpare,
				To:        lateTarget,
				Kind:      graph.EdgeCalls,
				FilePath:  "consumer/app.go",
				Line:      99,
				CrossRepo: true,
			}})
		}
	})
	t.Cleanup(restore)

	require.NoError(t, s.DrainUnreferencedBaseRepoRowsContext(t.Context(), "provider"))
	require.True(t, injected)
	require.NoError(t, injectErr)

	// Both the late target node and the late incoming cross-repo edge must
	// survive the drain so the final atomic PurgeRepoWithRestubsContext can
	// restub the edge instead of silently deleting it.
	require.NotNil(t, s.GetNode(lateTarget), "late-referenced node must survive drain")
	lateCalls := s.GetOutEdges(untrackBoundarySpare)
	require.Len(t, lateCalls, 1)
	require.Equal(t, lateTarget, lateCalls[0].To)
}
