package store_sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestAnalysisReadersDoNotTakeWriteMu(t *testing.T) {
	store, err := Open(filepathForAnalysisTest(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	generation := buildAnalysisQueryFixture(t, store)

	// These are the remaining read-only methods after point/list metrics.
	// Keep the exact returned ordering and cursor as part of each result.
	cases := []struct {
		name string
		read func(generation int64) (any, error)
	}{
		{"top_metrics", func(generation int64) (any, error) {
			rows, next, err := store.TopAnalysisNodeMetrics(generation, graph.AnalysisMetricPageRank, 2, nil)
			return []any{rows, next}, err
		}},
		{"community_summaries", func(generation int64) (any, error) {
			rows, next, err := store.ListAnalysisCommunitySummaries(generation, 1, "")
			return []any{rows, next}, err
		}},
		{"community_members", func(generation int64) (any, error) {
			rows, next, err := store.AnalysisCommunityMembers(generation, "c1", 1, "")
			return []any{rows, next}, err
		}},
		{"process_summaries", func(generation int64) (any, error) {
			rows, next, err := store.ListAnalysisProcessSummaries(generation, 1, "")
			return []any{rows, next}, err
		}},
		{"process_steps", func(generation int64) (any, error) {
			rows, next, err := store.AnalysisProcessSteps(generation, "p1", 1, -1)
			return []any{rows, next}, err
		}},
		{"processes_for_nodes", func(generation int64) (any, error) {
			return store.AnalysisProcessesForNodes(generation, []string{"n3", "n1"})
		}},
		{"concepts", func(generation int64) (any, error) {
			return store.AnalysisConcepts(generation, []string{"beta", "alpha"}, graph.AnalysisConceptForward)
		}},
		{"concept_page", func(generation int64) (any, error) {
			rows, next, err := store.ListAnalysisConcepts(generation, 2, "")
			return []any{rows, next}, err
		}},
		{"blob", func(generation int64) (any, error) {
			payload, found, err := store.LoadAnalysisBlob(generation, graph.AnalysisBlobAdjacency)
			return []any{payload, found}, err
		}},
	}

	t.Run("active", func(t *testing.T) {
		for _, reader := range cases {
			t.Run(reader.name, func(t *testing.T) {
				want, err := reader.read(generation)
				require.NoError(t, err)
				assertAnalysisReadWhileWriterHeld(t, store, want, func() (any, error) {
					return reader.read(generation)
				})
			})
		}
	})

	buildMinimalAnalysisGeneration(t, store, "new", 0, true)
	t.Run("inactive_after_generation_switch", func(t *testing.T) {
		for _, reader := range cases {
			t.Run(reader.name, func(t *testing.T) {
				_, err := reader.read(generation)
				require.ErrorIs(t, err, graph.ErrAnalysisGenerationInactive)
			})
		}
	})
}

func assertAnalysisReadWhileWriterHeld(t *testing.T, store *Store, want any, read func() (any, error)) {
	t.Helper()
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
		value any
		err   error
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
		value, err := read()
		reply <- result{value: value, err: err}
	}()
	<-started
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case got := <-reply:
		require.NoError(t, got.err)
		require.Equal(t, want, got.value)
	case <-timer.C:
		t.Fatal("mandatory checked reader did not return while writeMu was held")
	}
}
