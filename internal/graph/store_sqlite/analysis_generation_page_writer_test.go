package store_sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestListAnalysisNodeMetricsDoesNotTakeWriteMu(t *testing.T) {
	store, err := Open(filepathForAnalysisTest(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	revision := store.AnalysisMutationRevision()
	generation, accepted, err := store.BeginAnalysisGeneration(revision, graph.AnalysisGenerationHeader{
		FormatVersion: 77, NodeCount: 2, PageRankMax: 1,
	})
	requireAnalysisAccepted(t)(accepted, err)
	requireAnalysisAccepted(t)(store.AppendAnalysisNodes(revision, generation, []graph.AnalysisNodeMetric{
		{NodeID: "page-b", PageRank: 0.5},
		{NodeID: "page-a", PageRank: 1},
	}))
	requireAnalysisAccepted(t)(store.PutAnalysisBlob(revision, generation, graph.AnalysisBlob{
		Component: graph.AnalysisBlobAdjacency, Payload: []byte("adjacency"),
	}))
	requireAnalysisAccepted(t)(store.PutAnalysisBlob(revision, generation, graph.AnalysisBlob{
		Component: graph.AnalysisBlobLeiden, Payload: []byte("leiden"),
	}))
	for component, count := range map[graph.AnalysisComponent]int{
		graph.AnalysisComponentNodes: 2, graph.AnalysisComponentCommunities: 0,
		graph.AnalysisComponentProcesses: 0, graph.AnalysisComponentConcepts: 0,
		graph.AnalysisComponentAdjacency: 1, graph.AnalysisComponentLeiden: 1,
	} {
		requireAnalysisAccepted(t)(store.SealAnalysisComponent(revision, generation, component, count))
	}
	requireAnalysisAccepted(t)(store.ActivateAnalysisGeneration(revision, generation))
	want, cursor, err := store.ListAnalysisNodeMetrics(generation, 1, "")
	require.NoError(t, err)
	require.Equal(t, "page-a", cursor)
	require.Len(t, want, 1)
	require.Positive(t, want[0].RowID)
	require.Equal(t, graph.AnalysisNodeMetric{RowID: want[0].RowID, NodeID: "page-a", PageRank: 1}, want[0])

	t.Run("active_page_while_writer_held", func(t *testing.T) {
		locked, release, writerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(writerDone)
			store.writeMu.Lock()
			defer store.writeMu.Unlock()
			close(locked)
			<-release
		}()
		<-locked

		type result struct {
			rows   []graph.AnalysisNodeMetric
			cursor string
			err    error
		}
		started, readDone := make(chan struct{}), make(chan struct{})
		reply := make(chan result, 1)
		defer func() {
			close(release)
			<-writerDone
			<-readDone
		}()
		go func() {
			defer close(readDone)
			close(started)
			rows, next, err := store.ListAnalysisNodeMetrics(generation, 1, "")
			reply <- result{rows: rows, cursor: next, err: err}
		}()
		<-started
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case got := <-reply:
			require.NoError(t, got.err)
			require.Equal(t, want, got.rows)
			require.Equal(t, cursor, got.cursor)
		case <-timer.C:
			t.Fatal("mandatory ListAnalysisNodeMetrics could not return its active page while writeMu was held")
		}
	})

	t.Run("cursor_refuses_switched_generation", func(t *testing.T) {
		rows, next, err := store.ListAnalysisNodeMetrics(generation, 1, cursor)
		require.NoError(t, err)
		require.Empty(t, next)
		require.Len(t, rows, 1)
		require.Equal(t, "page-b", rows[0].NodeID)
		replacement := buildMinimalAnalysisGeneration(t, store, "replacement", 0, true)
		rows, next, err = store.ListAnalysisNodeMetrics(generation, 1, cursor)
		require.ErrorIs(t, err, graph.ErrAnalysisGenerationInactive)
		require.Empty(t, rows)
		require.Empty(t, next)
		rows, _, err = store.ListAnalysisNodeMetrics(replacement, 1, "")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "replacement-node", rows[0].NodeID)
	})
}
