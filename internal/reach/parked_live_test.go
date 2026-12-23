package reach

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

type pinnedStore struct {
	graph.Store
	generation int64
}

func (s pinnedStore) ViewGeneration() int64 { return s.generation }

type opaqueReader struct{ graph.Reader }

// kindReads counts the seed scope reads a live walk adds.
type kindReads struct {
	graph.Reader
	n *atomic.Int64
}

func (r kindReads) Base() graph.Reader { return r.Reader }
func (r kindReads) GetNodesByIDs(ids []string) map[string]*graph.Node {
	r.n.Add(1)
	return r.Reader.GetNodesByIDs(ids)
}

// A live walk crosses the same parked relations as an indexed lookup, however
// many layers lie between its reader and the indexed store.
func TestLiveWalkReportsParkedRelations(t *testing.T) {
	newStore := func() *graph.Graph {
		g := graph.New()
		g.AddBatch([]*graph.Node{
			{ID: "repo/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "repo/a.go", RepoPrefix: "repo"},
			{ID: "far/b.go::B", Name: "B", Kind: graph.KindFunction, FilePath: "far/b.go", RepoPrefix: "far"},
		}, nil)
		return g
	}
	g, other := newStore(), newStore()
	overlay := func(base graph.Reader) graph.Reader {
		return graph.NewOverlaidView(base, graph.NewOverlayLayer())
	}
	walk := func(ctx context.Context, r graph.Reader, seeds ...string) bool {
		return WalkImpactLive(ctx, r, seeds, 10, func(int, []Entry) bool { return true }).Pending
	}
	// Learn that the two repositories are not coupled.
	BeginRepoTopologyMutation(g, "repo")(false, nil)

	const seed = "repo/a.go::A"
	require.False(t, walk(t.Context(), overlay(g), seed))
	ParkRepoTopology(g, "repo")
	defer UnparkRepoTopology(g, "repo")
	for name, tc := range map[string]struct {
		reader graph.Reader
		want   bool
	}{
		"store":                       {g, true},
		"buffer":                      {overlay(g), true},
		"buffer over checkout layer":  {overlay(overlay(g)), true},
		"wrapper that hides its base": {opaqueReader{overlay(g)}, true},
		"another store":               {overlay(other), false},
		"generation of its own":       {overlay(pinnedStore{g, 7}), false},
	} {
		require.Equal(t, tc.want, walk(t.Context(), tc.reader, seed), name)
	}
	_, _, _, _, indexed := LookupContext(t.Context(), g, "far/b.go::B")
	require.Equal(t, indexed.Pending, walk(t.Context(), overlay(g), "far/b.go::B"), "same scope as the indexed lookup")
	require.True(t, walk(t.Context(), overlay(g), "far/b.go::B", seed), "any seed's repository counts")

	started := time.Now()
	ctx, pending := WithParkedWait(t.Context(), time.Now().Add(150*time.Millisecond))
	require.True(t, walk(ctx, overlay(g), seed))
	require.True(t, pending())
	require.GreaterOrEqual(t, time.Since(started), 100*time.Millisecond, "a caller that asked for fresh relations waits")

	timer := time.AfterFunc(50*time.Millisecond, func() { UnparkRepoTopology(g, "repo") })
	defer timer.Stop()
	ctx, pending = WithParkedWait(t.Context(), time.Now().Add(20*time.Second))
	require.False(t, walk(ctx, overlay(g), seed))
	require.False(t, pending())

	// Relations parked while the walk ran are missing from it too.
	raced := &parkingReader{Reader: overlay(g), park: func() { ParkRepoTopology(g, "repo") }}
	require.True(t, walk(t.Context(), raced, seed))
}

// parkingReader parks an edit on the walk's first read.
type parkingReader struct {
	graph.Reader
	park func()
}

func (r *parkingReader) Base() graph.Reader { return r.Reader }
func (r *parkingReader) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if r.park != nil {
		r.park()
		r.park = nil
	}
	return graph.ReadImpactEdges(ctx, r.Reader, ids, q)
}

// While nothing is parked a live walk reads nothing extra.
func TestLiveWalkChecksParkedRelationsWithoutReads(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{{ID: "repo/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "repo/a.go", RepoPrefix: "repo"}}, nil)
	var reads atomic.Int64
	r := kindReads{g, &reads}
	walk := func() Status {
		return WalkImpactLive(t.Context(), r, []string{"repo/a.go::A"}, 10, func(int, []Entry) bool { return true })
	}
	require.False(t, walk().Pending)
	require.Zero(t, reads.Load())
	ParkRepoTopology(g, "repo")
	defer UnparkRepoTopology(g, "repo")
	require.True(t, walk().Pending)
	require.NotZero(t, reads.Load())
}
