package store_sqlite

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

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
	s, plan, _ := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize*3+250)

	const concurrentWrites = 4
	startWriter := make(chan struct{})
	writerDone := make(chan struct{})
	var drainFinished atomic.Bool
	var completedMidDrain atomic.Int32
	var writerErr error
	go func() {
		defer close(writerDone)
		<-startWriter
		for i := 0; i < concurrentWrites; i++ {
			id := fmt.Sprintf("consumer/app.go::WrittenBetweenChunks%d", i)
			if err := s.AddBatchChecked([]*graph.Node{{
				ID:         id,
				Name:       fmt.Sprintf("WrittenBetweenChunks%d", i),
				RepoPrefix: "consumer",
				FilePath:   "consumer/app.go",
				Kind:       graph.KindFunction,
			}}, nil); err != nil {
				writerErr = err
				return
			}
			if !drainFinished.Load() {
				completedMidDrain.Add(1)
			}
		}
	}()

	var edgeChunks, nodeChunks int
	restore := SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		switch phase {
		case "outgoing_edges":
			edgeChunks++
			if edgeChunks == 1 {
				// Release the concurrent writer goroutine without waiting here
				// so it races and waits on writeMu while the drain's remaining
				// chunks run.
				close(startWriter)
			}
		case "unreferenced_nodes":
			nodeChunks++
			if nodeChunks == 2 {
				// Ensure the concurrent writes finish before the drain ends,
				// even on a heavily loaded CI runner (writeMu is free here).
				select {
				case <-writerDone:
				case <-time.After(10 * time.Second):
					t.Error("concurrent writer did not finish between drain chunks")
				}
			}
		}
	})
	t.Cleanup(restore)

	require.NoError(t, s.DrainUnreferencedBaseRepoRowsContext(t.Context(), "provider"))
	drainFinished.Store(true)
	<-writerDone
	require.NoError(t, writerErr)
	require.Equal(t, int32(concurrentWrites), completedMidDrain.Load(),
		"expected every concurrent write to complete before the drain finished")
	require.GreaterOrEqual(t, edgeChunks, 4, "expected outgoing-edge drain to split into chunks")
	require.GreaterOrEqual(t, nodeChunks, 4, "expected node drain to split into chunks")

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
	for i := 0; i < concurrentWrites; i++ {
		require.NotNil(t, s.GetNode(fmt.Sprintf("consumer/app.go::WrittenBetweenChunks%d", i)))
	}
	calls = s.GetOutEdges(untrackBoundaryCaller)
	require.Len(t, calls, 1)
	require.Equal(t, untrackBoundaryStub, calls[0].To)
}

func TestDrainUnreferencedBaseRepoRowsPreservesLateIncomingEdge(t *testing.T) {
	s, basePlan, lateTarget := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize*2+250)

	// Simulate an edit in a healthy repository that adds a cross-repo edge
	// pointing at a provider node in a later chunk while the drain is running.
	var injected bool
	var injectErr error
	lateEdge := &graph.Edge{
		From:      untrackBoundarySpare,
		To:        lateTarget,
		Kind:      graph.EdgeCalls,
		FilePath:  "consumer/app.go",
		Line:      99,
		CrossRepo: true,
	}
	restore := SetBaseDrainChunkHookForTest(func(prefix, phase string, count int) {
		if phase == "unreferenced_nodes" && !injected {
			injected = true
			injectErr = s.AddBatchChecked(nil, []*graph.Edge{lateEdge})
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

	// Close the loop: plan restubs including the late edge, run the atomic
	// PurgeRepoWithRestubsContext cut, and verify both edges were restubbed.
	const lateStub = "external::provider::late"
	lateRestub := *lateEdge
	lateRestub.To = lateStub
	lateRestub.CrossRepo = false
	fullPlan := append(basePlan, []graph.EdgeReindex{{
		Edge:  &lateRestub,
		OldTo: lateTarget,
	}})
	rev, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	committed, err := s.PurgeRepoWithRestubsContext(t.Context(), "provider", rev, fullPlan)
	require.NoError(t, err)
	require.True(t, committed)
	require.Empty(t, s.GetRepoNodes("provider"))

	calls := s.GetOutEdges(untrackBoundaryCaller)
	require.Len(t, calls, 1)
	require.Equal(t, untrackBoundaryStub, calls[0].To)
	lateCalls = s.GetOutEdges(untrackBoundarySpare)
	require.Len(t, lateCalls, 1)
	require.Equal(t, lateStub, lateCalls[0].To, "late incoming edge must be restubbed by the final purge")
}

// TestDrainUnreferencedBaseRepoRowsPreservesCrossGenerationIncomingEdge checks
// that a base node targeted by an edge in another generation (for example a
// surviving repository's dedicated or worktree generation) is kept by the drain
// so PurgeRepoWithRestubsContext sees its ID and deletes the cross-generation
// edge instead of leaving a dangling endpoint behind.
func TestDrainUnreferencedBaseRepoRowsPreservesCrossGenerationIncomingEdge(t *testing.T) {
	s, plan, crossGenTarget := seedLargeBaseDrainFixture(t, basePurgeNodeChunkSize*2+250)

	const otherGen int64 = 42
	other := s.AtGeneration(otherGen)
	require.NoError(t, other.AddBatchChecked(nil, []*graph.Edge{{
		From:      untrackBoundarySpare,
		To:        crossGenTarget,
		Kind:      graph.EdgeCalls,
		FilePath:  "consumer/app.go",
		Line:      120,
		CrossRepo: true,
	}}))
	require.Len(t, other.GetOutEdges(untrackBoundarySpare), 1)

	require.NoError(t, s.DrainUnreferencedBaseRepoRowsContext(t.Context(), "provider"))
	require.NotNil(t, s.GetNode(crossGenTarget), "node targeted by another generation's edge must survive drain")
	require.Len(t, other.GetOutEdges(untrackBoundarySpare), 1)

	rev, err := s.PayloadInputRevisionContext(t.Context())
	require.NoError(t, err)
	committed, err := s.PurgeRepoWithRestubsContext(t.Context(), "provider", rev, plan)
	require.NoError(t, err)
	require.True(t, committed)
	require.Empty(t, s.GetRepoNodes("provider"))
	require.Empty(t, other.GetOutEdges(untrackBoundarySpare),
		"final purge must remove cross-generation edges targeting the departed repository")
}

func TestStartupOrphanBaseDrainReportsBulkAndMissingIndexDeferral(t *testing.T) {
	s, _, kept := seedLargeBaseDrainFixture(t, 901)
	progress := func(string, int) { t.Error("a deferred drain reported committed progress") }
	ctx := t.Context()

	old := s.bulkWindowOpen.Swap(true)
	t.Cleanup(func() { s.bulkWindowOpen.Store(old) })
	require.ErrorIs(t, s.DrainStartupOrphanBaseRowsContext(ctx, "provider", progress), ErrStartupOrphanDeferred)
	require.ErrorIs(t, s.PurgeStartupOrphanContext(ctx, "provider"), ErrStartupOrphanDeferred)
	require.NoError(t, s.DrainUnreferencedBaseRepoRowsContext(ctx, "provider"), "confirmed drain fallback is unchanged")
	s.bulkWindowOpen.Store(old)

	_, err := s.writerDB.ExecContext(ctx, "DROP INDEX edges_by_to")
	require.NoError(t, err)
	require.ErrorIs(t, s.DrainStartupOrphanBaseRowsContext(ctx, "provider", progress), ErrStartupOrphanDeferred)
	require.ErrorIs(t, s.PurgeStartupOrphanContext(ctx, "provider"), ErrStartupOrphanDeferred)
	require.NoError(t, s.DrainUnreferencedBaseRepoRowsContext(ctx, "provider"), "confirmed missing-index fallback is unchanged")
	require.NotNil(t, s.GetNode(kept))
}

func TestStartupOrphanFinalSweepDefersLargeResidue(t *testing.T) {
	s := openPurgeStore(t)
	const prefix = "gone"
	nodes := make([]*graph.Node, purgeEdgeChunkRows+1)
	for i := range nodes {
		name := fmt.Sprintf("Old%05d", i)
		nodes[i] = &graph.Node{
			ID: "gone/main.go::" + name, Name: name, Kind: graph.KindFunction,
			FilePath: "gone/main.go", RepoPrefix: prefix,
		}
	}
	require.NoError(t, s.AddBatchChecked(nodes, nil))
	err := s.PurgeStartupOrphanContext(t.Context(), prefix)
	require.ErrorIs(t, err, ErrStartupOrphanDeferred)
	require.ErrorContains(t, err, "final residue exceeds")
	require.Len(t, s.GetRepoNodes(prefix), len(nodes), "deferred final transaction must leave the entire residue intact")
}
