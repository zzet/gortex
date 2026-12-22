package graph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadImpactEdgesDistinguishesCandidateAndPhysicalLimits(t *testing.T) {
	g := New()
	for i := range 60 {
		g.AddEdge(&Edge{From: "binding", To: "seed", Kind: EdgeParamOf, Line: i + 1})
	}
	for i := range 50 {
		g.AddEdge(&Edge{From: strconv.Itoa(i), To: "seed", Kind: EdgeCalls, Line: i + 1})
	}
	q := ImpactEdgeQuery{Limit: 50, ScanLimit: 110, Accept: func(k EdgeKind) bool { return k == EdgeCalls }}
	read := func() ImpactEdgeBatch {
		batch, err := ReadImpactEdges(t.Context(), g, []string{"seed", "seed", "empty"}, q)
		require.NoError(t, err)
		return batch
	}
	exact := read()
	require.False(t, exact.Truncated)
	require.Equal(t, 110, exact.Scanned)
	require.Len(t, exact.Rows["seed"], 50)
	require.Equal(t, "0", exact.Rows["seed"][0].From)
	require.Equal(t, "49", exact.Rows["seed"][49].From)
	g.AddEdge(&Edge{From: "extra", To: "seed", Kind: EdgeCalls})
	q.ScanLimit = 5000
	overflow := read()
	require.True(t, overflow.Truncated)
	require.Equal(t, 111, overflow.Scanned, "the proof row is charged")
	require.Equal(t, exact.Rows, overflow.Rows)
	q.ScanLimit = 60
	cut := read()
	require.True(t, cut.Truncated)
	require.Equal(t, 60, cut.Scanned)
	require.Empty(t, cut.Rows, "the 61st physical row is outside the allowance")
}

type impactPhysicalCounter struct {
	Reader
	limits  []int
	scanned int
}

func (r *impactPhysicalCounter) ReadImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	r.limits = append(r.limits, q.ScanLimit)
	batch, err := ReadImpactEdges(ctx, r.Reader, ids, q)
	r.scanned += batch.Scanned
	return batch, err
}

func TestReadImpactEdgesOverlayChargesHiddenRowsAcrossLayers(t *testing.T) {
	g := New()
	for i := range 5001 {
		g.AddEdge(&Edge{From: "old.go::Caller", To: "seed", Kind: EdgeCalls, FilePath: "old.go", Line: i + 1})
	}
	physical := &impactPhysicalCounter{Reader: g}
	lower, upper := NewOverlayLayer(), NewOverlayLayer()
	lower.MarkFile("old.go", true)
	lower.AddEdge(&Edge{From: "gone.go::Replaced", To: "seed", Kind: EdgeCalls, FilePath: "gone.go"})
	upper.MarkFile("gone.go", true)
	upper.AddNode("fresh.go", &Node{ID: "fresh.go::New", FilePath: "fresh.go", Kind: KindFunction})
	upper.AddEdge(&Edge{From: "fresh.go::New", To: "seed", Kind: EdgeCalls, FilePath: "fresh.go"})
	view := NewOverlaidViewWithLayers(physical, []OverlayLayerReader{lower, upper})
	batch, err := ReadImpactEdges(t.Context(), view, []string{"seed"}, ImpactEdgeQuery{Limit: 51, ScanLimit: 5000})
	require.NoError(t, err)
	require.True(t, batch.Truncated)
	require.Equal(t, 5000, batch.Scanned)
	require.Equal(t, []int{4998}, physical.limits)
	require.Equal(t, 4998, physical.scanned)
	require.Len(t, batch.Rows["seed"], 1)
	require.Equal(t, "fresh.go::New", batch.Rows["seed"][0].From)
}

func TestReadImpactEdgesOverlayPreservesRecordingAndEndpointOwnership(t *testing.T) {
	base := New()
	for i := range 60 {
		base.AddEdge(&Edge{From: "edit.go::Call", To: "seed", Kind: EdgeCalls, FilePath: "edit.go", Line: i + 1})
	}
	base.AddEdge(&Edge{From: "edit.go::Removed", To: "seed", Kind: EdgeCalls, FilePath: "other.go"})
	base.AddEdge(&Edge{From: "edit.go::Call", To: "seed", Kind: EdgeReferences, FilePath: "other.go", Confidence: .75})
	base.AddEdge(&Edge{From: "seed", To: "gone.go::Owner", Kind: EdgeParamOf, FilePath: "other.go"})
	layer := NewOverlayLayer()
	layer.MarkRemoved("Owner", "gone.go::Owner")
	layer.AddNode("edit.go", &Node{ID: "edit.go::Call", Kind: KindFunction, FilePath: "edit.go"})
	layer.AddEdge(&Edge{From: "edit.go::Call", To: "seed", Kind: EdgeCalls, FilePath: "edit.go", Confidence: 1})
	view := NewOverlaidView(base, layer)
	q := ImpactEdgeQuery{Limit: 2, ScanLimit: 100}
	batch, err := ReadImpactEdges(t.Context(), view, []string{"seed"}, q)
	require.NoError(t, err)
	require.False(t, batch.Truncated)
	require.Equal(t, 63, batch.Scanned)
	require.Len(t, batch.Rows["seed"], 2)
	require.Equal(t, EdgeReferences, batch.Rows["seed"][0].Kind)
	require.Equal(t, .75, batch.Rows["seed"][0].Confidence)
	require.Equal(t, EdgeCalls, batch.Rows["seed"][1].Kind)
	require.Equal(t, 1.0, batch.Rows["seed"][1].Confidence)
	q.Limit = 1
	prefix, err := ReadImpactEdges(t.Context(), view, []string{"seed"}, q)
	require.NoError(t, err)
	require.True(t, prefix.Truncated)
	require.Equal(t, batch.Rows["seed"][:1], prefix.Rows["seed"])
	q.Outgoing = true
	q.Accept = func(k EdgeKind) bool { return k == EdgeParamOf }
	owners, err := ReadImpactEdges(t.Context(), view, []string{"seed"}, q)
	require.NoError(t, err)
	require.False(t, owners.Truncated)
	require.Equal(t, 1, owners.Scanned)
	require.Empty(t, owners.Rows)
}

type legacyImpactPrefix struct {
	Reader
	limit int
}

func (r *legacyImpactPrefix) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*Edge, bool, error) {
	r.limit = limit
	return map[string][]*Edge{ids[0]: {
		{From: "p", To: ids[0], Kind: EdgeParamOf},
		{From: "caller", To: ids[0], Kind: EdgeCalls},
	}}, true, ctx.Err()
}

func TestReadImpactEdgesLegacyPrefixAndRefusal(t *testing.T) {
	legacy := &legacyImpactPrefix{}
	q := ImpactEdgeQuery{Limit: 51, ScanLimit: 3, Accept: func(k EdgeKind) bool { return k == EdgeCalls }}
	batch, err := ReadImpactEdges(t.Context(), legacy, []string{"seed"}, q)
	require.NoError(t, err)
	require.Equal(t, 2, legacy.limit)
	require.True(t, batch.Truncated)
	require.Equal(t, 3, batch.Scanned)
	require.Len(t, batch.Rows["seed"], 1)
	require.Equal(t, "caller", batch.Rows["seed"][0].From)
	// The light capability cannot satisfy a metadata-dependent visibility mask.
	q.WithMeta = true
	batch, err = ReadImpactEdges(t.Context(), legacy, []string{"seed"}, q)
	require.ErrorIs(t, err, ErrImpactEdgesUnsupported)
	require.True(t, batch.Truncated)
	// Hiding all capabilities must never cause a fetch of unrestricted disk rows.
	q.WithMeta = false
	batch, err = ReadImpactEdges(t.Context(), struct{ Reader }{}, []string{"seed"}, q)
	require.ErrorIs(t, err, ErrImpactEdgesUnsupported)
	require.True(t, batch.Truncated)
}

func TestSmallestImpactEdgesMatchesSortedPrefix(t *testing.T) {
	var edges []*Edge
	for i := range 200 {
		// Repeated sources exercise ties; nil and rejected kinds are skipped.
		edges = append(edges, &Edge{From: fmt.Sprintf("f-%03d", (i*37)%150), To: "t", Kind: EdgeCalls, Line: i % 7})
	}
	edges = append(edges, nil, &Edge{From: "f-000", To: "t", Kind: EdgeReferences}, &Edge{From: "p", To: "t", Kind: EdgeParamOf})
	accept := func(k EdgeKind) bool { return k != EdgeParamOf }
	var sorted []*Edge
	for _, e := range edges {
		if e != nil && accept(e.Kind) {
			sorted = append(sorted, e)
		}
	}
	slices.SortFunc(sorted, compareImpactEdges)
	descending := slices.Clone(edges)
	slices.Reverse(descending)
	for _, input := range [][]*Edge{edges, descending} {
		before := slices.Clone(input)
		for _, n := range []int{1, 2, 51, len(sorted) - 1, len(sorted), len(sorted) + 1} {
			require.Equal(t, sorted[:min(n, len(sorted))], smallestImpactEdges(input, n, accept), "n=%d", n)
		}
		require.Equal(t, before, input, "must not reorder reader-owned edges")
	}
}

func TestReadImpactEdgesMaskFailureIsNotAnExactEmpty(t *testing.T) {
	g := New()
	g.AddEdge(&Edge{From: "owner", To: "seed", Kind: EdgeCalls})
	failed := errors.New("endpoint read failed")
	q := ImpactEdgeQuery{Limit: 1, ScanLimit: 3}
	q = q.WithVisibility(func(context.Context, []*Edge) ([]*Edge, error) { return nil, failed })
	batch, err := ReadImpactEdges(t.Context(), g, []string{"seed"}, q)
	require.ErrorIs(t, err, failed)
	require.True(t, batch.Truncated)
	require.Equal(t, 1, batch.Scanned)
	require.Empty(t, batch.Rows)
}
