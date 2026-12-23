package query

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// edgeReads lists the out-edge reads of one walk: "node" for a read of one
// node, and for a batch the kinds it asked for, or "all".
type edgeReads []string

func (r *edgeReads) batch(kinds []graph.EdgeKind) {
	names := make([]string, len(kinds))
	for i, kind := range kinds {
		names[i] = string(kind)
	}
	*r = append(*r, strings.Join(names, ","))
}

type countedRevertStore interface {
	revertStore
	outReads() *edgeReads
}

type countedMemoryStore struct {
	*revertMemoryStore
	reads edgeReads
}

func (s *countedMemoryStore) outReads() *edgeReads { return &s.reads }

func (s *countedMemoryStore) GetOutEdges(id string) []*graph.Edge {
	s.reads = append(s.reads, "node")
	return s.revertMemoryStore.GetOutEdges(id)
}

func (s *countedMemoryStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.reads = append(s.reads, "all")
	return s.revertMemoryStore.GetOutEdgesByNodeIDs(ids)
}

func (s *countedMemoryStore) GetOutEdgesByNodeIDsKinds(ids []string, kinds []graph.EdgeKind) map[string][]*graph.Edge {
	s.reads.batch(kinds)
	return s.revertMemoryStore.GetOutEdgesByNodeIDsKinds(ids, kinds)
}

type countedSQLiteStore struct {
	*revertSQLiteStore
	reads edgeReads
}

func (s *countedSQLiteStore) outReads() *edgeReads { return &s.reads }

func (s *countedSQLiteStore) GetOutEdges(id string) []*graph.Edge {
	s.reads = append(s.reads, "node")
	return s.revertSQLiteStore.GetOutEdges(id)
}

func (s *countedSQLiteStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.reads = append(s.reads, "all")
	return s.revertSQLiteStore.GetOutEdgesByNodeIDs(ids)
}

func (s *countedSQLiteStore) GetOutEdgesByNodeIDsKinds(ids []string, kinds []graph.EdgeKind) map[string][]*graph.Edge {
	s.reads.batch(kinds)
	return s.revertSQLiteStore.GetOutEdgesByNodeIDsKinds(ids, kinds)
}

func countOutReads(t *testing.T, s revertStore) countedRevertStore {
	t.Helper()
	switch s := s.(type) {
	case *revertMemoryStore:
		return &countedMemoryStore{revertMemoryStore: s}
	case *revertSQLiteStore:
		return &countedSQLiteStore{revertSQLiteStore: s}
	}
	t.Fatalf("no counting store for %T", s)
	return nil
}

// The graph has only calls to follow, so a call chain makes the same walk as
// the dependencies and its reads are the walk's own. The capability route has
// loaded every edge of the nodes it expanded; the others have not seen the
// reads.
func TestGetDependencies_GuardRevertedReadsCostAtMostOneReadOfReads(t *testing.T) {
	for _, rt := range revertRoutes {
		t.Run(rt.name, func(t *testing.T) {
			g := countOutReads(t, rt.open(t))
			addRevertFunction(g, revertSeed)
			for i := range rt.callees {
				callee := fmt.Sprintf("r/b.go::Callee%d", i)
				addRevertFunction(g, callee)
				addRevertEdge(g, revertSeed, callee, graph.EdgeCalls, 101+i)
			}
			addRevertedRead(g, revertSeed, "unresolved::Free", 10)
			addRevertedRead(g, revertChild, "unresolved::Handle", 11)
			opts := rt.opts
			opts.Depth, opts.Limit = 2, 50

			chain := NewEngine(g).GetCallChain(revertSeed, opts)
			require.Equal(t, rt.route, g.usedRoute(), "the walk took another route than this case is about")
			want := append(edgeReads{}, *g.outReads()...)
			if rt.route != "capability " {
				want = append(want, "reads")
			}

			*g.outReads() = nil
			sg := NewEngine(g).GetDependencies(revertSeed, opts)
			require.Len(t, sg.Nodes, len(chain.Nodes))
			require.Len(t, sg.Boundaries, 2)
			assert.Equal(t, want, *g.outReads())
		})
	}
}

// The boundaries of the walk come first, then the reverted reads, node by node
// in the order the walk expanded them.
func TestGetDependencies_GuardRevertedReadBoundaryOrder(t *testing.T) {
	forEachRevertRoute(t, 1, func(t *testing.T, g graph.Store, _ int, walk revertWalk) {
		addRevertedRead(g, revertSeed, "unresolved::First", 10)
		addRevertedRead(g, revertSeed, "unresolved::Second", 20)
		addRevertedRead(g, revertChild, "unresolved::Third", 5)
		addExternalCall(g, "external::call", 200)

		var targets []string
		for _, b := range walk(2, 50).Boundaries {
			targets = append(targets, b.Target)
		}
		assert.Equal(t, []string{"external::call", "First", "Second", "Third"}, targets)
	})
}

// revertCancelBatchStore ends the request while the walk loads the edges of the
// nodes the capability reached.
type revertCancelBatchStore struct {
	*graph.Graph
	cancel context.CancelFunc
}

func (s *revertCancelBatchStore) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	s.cancel()
	return s.Graph.GetOutEdgesByNodeIDs(ids)
}

func TestGetDependencies_CancelledCapabilityWalkReportsNoGuardRevertedRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := &revertCancelBatchStore{Graph: graph.New(), cancel: cancel}
	addRevertFunction(g, revertSeed)
	addRevertedRead(g, revertSeed, "unresolved::Free", 10)

	sg := NewEngine(g).GetDependencies(revertSeed, QueryOptions{Depth: 2, Limit: 50, Context: ctx})
	require.Error(t, ctx.Err(), "the walk was cancelled in its edge read")
	assert.Empty(t, sg.Boundaries)
	assert.False(t, sg.LowerBound)
}
