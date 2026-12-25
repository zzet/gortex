//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
)

// incomingRefusalStore makes the bounded incoming admission refuse without
// building a corpus large enough to reach the real ceiling: while refuse is
// set, or from incoming read number refuseFrom on, every incoming read reports
// one more row than the admission allows.
type incomingRefusalStore struct {
	graph.Store
	refuse     atomic.Bool
	refuseFrom atomic.Int64
	reads      atomic.Int64
}

func (s *incomingRefusalStore) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	read := s.reads.Add(1)
	rows := s.Store.GetInEdgesByNodeIDs(ids)
	if (s.refuse.Load() || s.refuseFrom.Load() > 0 && read >= s.refuseFrom.Load()) && len(ids) > 0 {
		edge := &graph.Edge{From: "caller", To: ids[0], Kind: graph.EdgeCalls}
		batch := make([]*graph.Edge, graph.MaxIncomingSourceCandidateRows+1)
		for i := range batch {
			batch[i] = edge
		}
		rows[ids[0]] = batch
	}
	return rows
}

// A warm restart that reparsed only the file defining Serve must still bind
// the callers parked on Serve's stubs in other files. When the exact
// frontier's incoming leg is refused for size, the startup resolve has to fall
// back to the whole-graph pass instead of leaving those callers unresolved,
// and same-repository callers must be bound before compute-ready fires.
func TestRunPreEnrichResolveFilesFallsBackOnIncomingRefusal(t *testing.T) {
	for _, tc := range []struct {
		name                string
		refuseSame, refuseX bool
		// refuseFrom lets the startup preflight (the first incoming read)
		// admit and the exact pass that follows refuse.
		refuseFrom int64
	}{
		{name: "admitted"},
		{name: "same_repo", refuseSame: true},
		{name: "same_repo_after_preflight", refuseFrom: 2},
		{name: "cross_repo", refuseX: true},
		{name: "both", refuseSame: true, refuseX: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mi, base, call := newPreEnrichSlugFixture(t, true)
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			base.AddNode(&graph.Node{ID: "b/use.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "b/use.go", Language: "go", RepoPrefix: "b", WorkspaceID: "shared"})
			local := &graph.Edge{From: "b/use.go::Use", To: "b::unresolved::Serve", Kind: graph.EdgeCalls, FilePath: "b/use.go", Line: 4}
			base.AddEdge(local)
			store := &incomingRefusalStore{Store: base}
			store.refuseFrom.Store(tc.refuseFrom)
			store.refuse.Store(tc.refuseSame)
			mi.graph = store
			core, logs := observer.New(zap.InfoLevel)
			mi.logger = zap.New(core)
			hooks := 0
			localAtReady := ""

			err := mi.RunPreEnrichResolveFiles(context.Background(), []string{"b/b.go"}, func() {
				hooks++
				localAtReady = local.To
				store.refuse.Store(tc.refuseX)
				store.refuseFrom.Store(0)
			})

			require.NoError(t, err)
			require.Equal(t, 1, hooks, "compute-ready must fire exactly once")
			require.Positive(t, store.reads.Load(), "the bounded incoming admission must be exercised")
			require.Equal(t, "b/b.go::Serve", localAtReady, "same-repo caller was unresolved when compute-ready fired")
			require.Equal(t, "b/b.go::Serve", local.To, "same-repo caller into the changed file stayed unresolved")
			require.Equal(t, "b/b.go::Serve", call.To, "cross-repo caller into the changed file stayed unresolved")
			exactPasses := logs.FilterMessage("resolver: incremental files phases").Len()
			if tc.refuseSame {
				require.Zero(t, exactPasses, "a refused preflight must choose the whole-graph pass before the exact pass reads the frontier")
			} else {
				require.Equal(t, 1, exactPasses)
			}
			linked := 1
			if tc.refuseSame || tc.refuseFrom > 0 {
				linked = 0 // the whole-graph pass has done it
			}
			require.Equal(t, linked, logs.FilterMessage("startup resolve: arguments linked to parameters").Len())
		})
	}
}
