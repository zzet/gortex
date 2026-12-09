package store_sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestAnalysisNodeMetricsDoesNotTakeWriteMu(t *testing.T) {
	store, err := Open(filepathForAnalysisTest(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	generation := buildMinimalAnalysisGeneration(t, store, "held", 0, true)
	ids := []string{"held-node"}
	want, err := store.AnalysisNodeMetrics(generation, ids)
	require.NoError(t, err)
	require.Len(t, want, 1)
	require.Positive(t, want[0].RowID)
	require.Equal(t, graph.AnalysisNodeMetric{
		RowID: want[0].RowID, NodeID: "held-node", CommunityID: "held-community",
		PageRank: 1, Authority: 1, Hub: 1,
	}, want[0])

	t.Run("active_read_while_writer_held", func(t *testing.T) {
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
			rows []graph.AnalysisNodeMetric
			err  error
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
			rows, err := store.AnalysisNodeMetrics(generation, ids)
			reply <- result{rows: rows, err: err}
		}()
		<-started
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case got := <-reply:
			require.NoError(t, got.err)
			require.Equal(t, want, got.rows)
		case <-timer.C:
			t.Fatal("mandatory AnalysisNodeMetrics could not return its active row while writeMu was held")
		}
	})

	t.Run("inactive_after_generation_switch", func(t *testing.T) {
		next := buildMinimalAnalysisGeneration(t, store, "replacement", 0, true)
		rows, err := store.AnalysisNodeMetrics(generation, ids)
		require.ErrorIs(t, err, graph.ErrAnalysisGenerationInactive)
		require.Empty(t, rows)
		rows, err = store.AnalysisNodeMetrics(next, []string{"replacement-node"})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "replacement-node", rows[0].NodeID)
	})
}
