package resolver

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// noOutgoingStore fails the test if the preflight reads outgoing adjacency:
// the point of the preflight is to decide before that read happens.
type noOutgoingStore struct {
	graph.Store
	t *testing.T
}

func (s noOutgoingStore) GetOutEdgesByNodeIDs([]string) map[string][]*graph.Edge {
	s.t.Fatal("preflight read outgoing adjacency")
	return nil
}

// The preflight must reach the same admission verdict as the exact pass's own
// incoming leg over the same files, without reading the frontier's outgoing
// edges. SQLite exercises the kind-filtered file index; the refused shape runs
// in memory only because loading it into SQLite dominates the test's time.
func TestIncomingFilePreflightMatchesCollectorAdmission(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, fanIn := range []int{64, graph.MaxIncomingSourceCandidateRows + 1} {
			name := "admitted"
			if fanIn > graph.MaxIncomingSourceCandidateRows {
				name = "refused"
				if backend == "sqlite" {
					continue
				}
			}
			t.Run(backend+"/"+name, func(t *testing.T) {
				memory, changed := incomingFanOutGraph(t, fanIn)
				var store graph.Store = memory
				if backend == "sqlite" {
					disk, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, disk.Close()) })
					disk.AddBatch(memory.AllNodes(), memory.AllEdges())
					store = disk
				}
				files := []string{changed, changed, "", "missing.go"}

				fact, err := PreflightIncomingFiles(t.Context(), noOutgoingStore{Store: store, t: t}, files, nil)

				frontier := New(store).collectIncrementalFileFrontier(files)
				require.Equal(t, frontier.incomingAdmission, fact)
				var preflightLimit, collectorLimit *graph.BoundedLocalizationLimitError
				require.Equal(t, errors.As(frontier.incomingRefusal, &collectorLimit), errors.As(err, &preflightLimit))
				require.Equal(t, fanIn > graph.MaxIncomingSourceCandidateRows, fact.Refused)
				require.Equal(t, fanIn, fact.Inspected)
			})
		}
	}
}

// A canceled startup is not a refusal: the caller must stop, not escalate to
// the whole-graph pass.
func TestIncomingFilePreflightCanceledIsNotRefusal(t *testing.T) {
	store, file := incomingFanOutGraph(t, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	fact, err := PreflightIncomingFiles(ctx, store, []string{file}, nil)

	require.ErrorIs(t, err, context.Canceled)
	require.False(t, fact.Refused)
}
