package store_sqlite

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestReadImpactEdgesSQLiteFilteredPrefixAcrossAnchors(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "filtered.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var edges []*graph.Edge
	for i := range 140 {
		edges = append(edges, &graph.Edge{From: "bean", To: "z", Kind: graph.EdgeCalls, Line: i + 1, Meta: map[string]any{"via": "spring.Bean"}})
	}
	edges = append(edges,
		&graph.Edge{From: "first", To: "z", Kind: graph.EdgeCalls, Line: 141, Confidence: .75, ConfidenceLabel: "INFERRED", Origin: graph.OriginLSPResolved},
		&graph.Edge{From: "second", To: "z", Kind: graph.EdgeReferences},
		&graph.Edge{From: "third", To: "zz", Kind: graph.EdgeCalls},
	)
	s.AddBatch(nil, edges)
	q := graph.ImpactEdgeQuery{Limit: 2, ScanLimit: 5000, WithMeta: true}
	q = q.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
		visible := rows[:0]
		for _, edge := range rows {
			if edge.Meta["via"] != "spring.Bean" {
				visible = append(visible, edge)
			}
		}
		return visible, ctx.Err()
	})
	read := func() graph.ImpactEdgeBatch {
		batch, err := graph.ReadImpactEdges(t.Context(), s, []string{"zz", "z", "zz"}, q)
		require.NoError(t, err)
		return batch
	}
	prefix := read()
	require.True(t, prefix.Truncated)
	require.Equal(t, 142, prefix.Scanned)
	require.Len(t, prefix.Rows["z"], 2)
	require.Empty(t, prefix.Rows["zz"])
	first := prefix.Rows["z"][0]
	require.Equal(t, "first", first.From)
	require.Equal(t, .75, first.Confidence)
	require.Equal(t, "INFERRED", first.ConfidenceLabel)
	require.Equal(t, graph.OriginLSPResolved, first.Origin)
	require.Equal(t, "second", prefix.Rows["z"][1].From)
	q.Limit = 3
	exact := read()
	require.False(t, exact.Truncated)
	require.Equal(t, 143, exact.Scanned)
	require.Equal(t, prefix.Rows["z"], exact.Rows["z"])
	require.Len(t, exact.Rows["zz"], 1)
	require.Equal(t, "third", exact.Rows["zz"][0].From)
	q.ScanLimit = 140
	cut := read()
	require.True(t, cut.Truncated)
	require.Equal(t, 140, cut.Scanned)
	require.Empty(t, cut.Rows)
}

func TestReadImpactEdgesSQLiteResumesIncomingRows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "resume.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var edges []*graph.Edge
	for _, to := range []string{"b", "c", "a"} {
		for i := 299; i >= 0; i-- {
			edges = append(edges, &graph.Edge{From: "f" + strconv.Itoa(i%3), To: to, Kind: graph.EdgeCalls, FilePath: strconv.Itoa(i%2) + ".go", Line: i + 1})
		}
		edges = append(edges, &graph.Edge{From: "f0", To: to, Kind: graph.EdgeReferences})
	}
	s.AddBatch(nil, edges)
	q := graph.ImpactEdgeQuery{Limit: 1000, ScanLimit: 5000}
	want, err := s.ReadImpactEdges(t.Context(), []string{"b", "c", "a"}, q)
	require.NoError(t, err)
	require.Equal(t, 903, want.Scanned)
	for _, to := range []string{"a", "b", "c"} {
		require.Len(t, want.Rows[to], 301)
		require.True(t, slices.IsSortedFunc(want.Rows[to], func(x, y *graph.Edge) int {
			return cmp.Or(cmp.Compare(x.Kind, y.Kind), cmp.Compare(x.From, y.From), cmp.Compare(x.FilePath, y.FilePath), cmp.Compare(x.Line, y.Line))
		}))
	}
	q.Limit = 302
	q = q.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
		visible := rows[:0]
		for _, edge := range rows {
			if edge.Kind == graph.EdgeReferences {
				visible = append(visible, edge)
			}
		}
		return visible, ctx.Err()
	})
	masked, err := s.ReadImpactEdges(t.Context(), []string{"b", "c", "a"}, q)
	require.NoError(t, err)
	require.False(t, masked.Truncated)
	require.Equal(t, 903, masked.Scanned)
	for _, to := range []string{"a", "b", "c"} {
		require.Equal(t, want.Rows[to][300:], masked.Rows[to])
	}
}

func TestReadImpactEdgesSQLiteDispatchPrefixAndCancellation(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "outgoing.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var edges []*graph.Edge
	for i := range 52 {
		edges = append(edges, &graph.Edge{From: "seed", To: "call", Line: i + 1, Kind: graph.EdgeCalls})
	}
	for i := range 50 {
		edges = append(edges, &graph.Edge{From: "seed", To: "iface::Method" + strconv.Itoa(i), Kind: graph.EdgeImplements})
	}
	s.AddBatch(nil, edges)
	q := graph.ImpactEdgeQuery{Limit: 50, ScanLimit: 5000, Outgoing: true, Accept: func(k graph.EdgeKind) bool {
		return k == graph.EdgeImplements || k == graph.EdgeOverrides
	}}
	read := func() graph.ImpactEdgeBatch {
		batch, err := s.ReadImpactEdges(t.Context(), []string{"seed"}, q)
		require.NoError(t, err)
		return batch
	}
	exact := read()
	require.False(t, exact.Truncated)
	require.Equal(t, 102, exact.Scanned)
	require.Len(t, exact.Rows["seed"], 50)
	for i, edge := range exact.Rows["seed"] {
		require.Equal(t, "iface::Method"+strconv.Itoa(i), edge.To)
	}
	s.AddEdge(&graph.Edge{From: "seed", To: "iface::More", Kind: graph.EdgeOverrides})
	s.AddEdge(&graph.Edge{From: "seed", To: "iface::Last", Kind: graph.EdgeOverrides})
	overflow := read()
	require.True(t, overflow.Truncated)
	require.Equal(t, 103, overflow.Scanned, "stop at the first qualifying proof row")
	require.Equal(t, exact.Rows, overflow.Rows)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q.Accept = func(graph.EdgeKind) bool { cancel(); return false }
	partial, err := s.ReadImpactEdges(ctx, []string{"seed"}, q)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, partial.Truncated)
	require.Equal(t, 1, partial.Scanned)
	cancelled, err := s.ReadImpactEdges(ctx, []string{"seed"}, q)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, cancelled.Scanned)
}

func TestReadImpactEdgesSQLiteLightPreservesTypeOrigin(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "type.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.AddEdge(&graph.Edge{From: "p", To: "types.go::T", Kind: graph.EdgeTypedAs, Origin: graph.OriginLSPResolved, Confidence: .8, ConfidenceLabel: "INFERRED"})
	batch, err := s.ReadImpactEdges(t.Context(), []string{"types.go::T"}, graph.ImpactEdgeQuery{Limit: 1, ScanLimit: 10})
	require.NoError(t, err)
	require.False(t, batch.Truncated)
	require.Len(t, batch.Rows["types.go::T"], 1)
	edge := batch.Rows["types.go::T"][0]
	require.Equal(t, graph.OriginLSPResolved, edge.Origin)
	require.Equal(t, .8, edge.Confidence)
	require.Equal(t, "INFERRED", edge.ConfidenceLabel)
}

func TestReadImpactEdgesSQLiteSpendsIncomingBudgetInIDOrder(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "unsorted.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	for _, to := range []string{"c", "a", "b"} {
		s.AddBatch(nil, []*graph.Edge{{From: "f", To: to, Kind: graph.EdgeCalls, Line: 1}, {From: "g", To: to, Kind: graph.EdgeCalls, Line: 1}})
	}
	ids := []string{"c", "a", "b", "a"}
	batch, err := s.ReadImpactEdges(t.Context(), ids, graph.ImpactEdgeQuery{Limit: 3, ScanLimit: 100})
	require.NoError(t, err)
	require.True(t, batch.Truncated)
	require.Len(t, batch.Rows["a"], 2)
	require.Len(t, batch.Rows["b"], 1)
	require.Empty(t, batch.Rows["c"])
	require.Equal(t, []string{"c", "a", "b", "a"}, ids)
}

func TestReadImpactEdgesSQLiteCutAnchorResumesUnderMask(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "masked.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var edges []*graph.Edge
	for i := 299; i >= 0; i-- {
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("c%03d", i), To: "z", Kind: graph.EdgeCalls, Line: 1})
	}
	s.AddBatch(nil, append(edges, &graph.Edge{From: "zzz", To: "z", Kind: graph.EdgeCalls, Line: 1}))
	_, err = s.writerDB.Exec(`UPDATE edges SET line = 'corrupt' WHERE from_key = (SELECT key FROM symbol_ids WHERE text = 'zzz')`)
	require.NoError(t, err)
	q := graph.ImpactEdgeQuery{Limit: 5, ScanLimit: 250}.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
		return slices.DeleteFunc(rows, func(e *graph.Edge) bool { return e.From > "c000" && e.From < "c200" }), ctx.Err()
	})
	batch, err := s.ReadImpactEdges(t.Context(), []string{"z"}, q)
	require.NoError(t, err)
	require.True(t, batch.Truncated)
	var from []string
	for _, e := range batch.Rows["z"] {
		from = append(from, e.From)
	}
	require.Equal(t, []string{"c000", "c200", "c201", "c202", "c203"}, from)
}

func TestReadImpactEdgesSQLiteCutIgnoresRowOrder(t *testing.T) {
	var edges []*graph.Edge
	for _, to := range []string{"a", "b"} {
		for i := range 6 {
			edges = append(edges, &graph.Edge{From: "c" + strconv.Itoa(i), To: to, Kind: graph.EdgeCalls, Line: 1})
		}
	}
	reversed := slices.Clone(edges)
	slices.Reverse(reversed)
	for _, tc := range []struct {
		name        string
		limit, scan int
		hidden      string
		want        []string
	}{
		{name: "below both limits", limit: 100, scan: 100, want: []string{"ac0", "ac1", "ac2", "ac3", "ac4", "ac5", "bc0", "bc1", "bc2", "bc3", "bc4", "bc5"}},
		{name: "above the visible limit", limit: 8, scan: 100, want: []string{"ac0", "ac1", "ac2", "ac3", "ac4", "ac5", "bc0", "bc1"}},
		{name: "above the scan limit", limit: 100, scan: 8, want: []string{"ac0", "ac1", "ac2", "ac3", "ac4", "ac5", "bc0", "bc1"}},
		{name: "mask reads past the cut anchor", limit: 2, scan: 100, hidden: "c1", want: []string{"ac0", "ac2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, rows := range [][]*graph.Edge{edges, reversed} {
				s, err := Open(filepath.Join(t.TempDir(), "order.sqlite"))
				require.NoError(t, err)
				s.AddBatch(nil, rows)
				q := graph.ImpactEdgeQuery{Limit: tc.limit, ScanLimit: tc.scan}
				if tc.hidden != "" {
					q = q.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
						return slices.DeleteFunc(rows, func(e *graph.Edge) bool { return e.From == tc.hidden }), ctx.Err()
					})
				}
				batch, err := s.ReadImpactEdges(t.Context(), []string{"b", "a"}, q)
				require.NoError(t, err)
				require.NoError(t, s.Close())
				var got []string
				for _, to := range []string{"a", "b"} {
					for _, e := range batch.Rows[to] {
						got = append(got, e.To+e.From)
					}
				}
				require.Equal(t, tc.want, got)
				require.Equal(t, len(tc.want) < len(edges), batch.Truncated)
			}
		})
	}
}

func TestReadImpactEdgesSQLiteCutAnchorReadsPastItsFirstPage(t *testing.T) {
	for _, tc := range []struct {
		name, anchor string
		skipped      graph.EdgeKind
		want         []string
	}{
		{name: "rejected kinds", anchor: "z", skipped: graph.EdgeImports, want: []string{"c0", "c1", "r0", "r1", "r2"}},
		{name: "rows the scanner drops", anchor: "f#param:x", skipped: graph.EdgeImplements, want: []string{"c0", "c1", "r0", "r1", "r2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "page.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			var edges []*graph.Edge
			for i := range 10 {
				n := strconv.Itoa(i)
				edges = append(edges,
					&graph.Edge{From: "s" + n, To: tc.anchor, Kind: graph.EdgeImports},
					&graph.Edge{From: "r" + n, To: tc.anchor, Kind: graph.EdgeReferences},
				)
			}
			edges = append(edges, &graph.Edge{From: "c0", To: tc.anchor, Kind: graph.EdgeCalls}, &graph.Edge{From: "c1", To: tc.anchor, Kind: graph.EdgeCalls})
			s.AddBatch(nil, edges)
			_, err = s.writerDB.Exec(`UPDATE edges SET kind = ? WHERE kind = ?`, tc.skipped, graph.EdgeImports)
			require.NoError(t, err)
			batch, err := s.ReadImpactEdges(t.Context(), []string{tc.anchor}, graph.ImpactEdgeQuery{Limit: 5, ScanLimit: 100, Accept: func(k graph.EdgeKind) bool {
				return k != graph.EdgeImports
			}})
			require.NoError(t, err)
			require.True(t, batch.Truncated)
			var from []string
			for _, e := range batch.Rows[tc.anchor] {
				from = append(from, e.From)
			}
			require.Equal(t, tc.want, from)
		})
	}
}

func TestReadImpactEdgesSQLiteScanCutKeepsRowsAfterDroppedOnes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "dropped.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	edges := []*graph.Edge{{From: "c0", To: "a", Kind: graph.EdgeCalls}, {From: "c1", To: "a", Kind: graph.EdgeCalls}}
	for i := range 10 {
		n := strconv.Itoa(i)
		if i < 5 {
			edges = append(edges, &graph.Edge{From: "s" + n, To: "z#param:x", Kind: graph.EdgeImports})
		}
		edges = append(edges, &graph.Edge{From: "r" + n, To: "z#param:x", Kind: graph.EdgeReferences})
	}
	s.AddBatch(nil, edges)
	_, err = s.writerDB.Exec(`UPDATE edges SET kind = ? WHERE kind = ?`, graph.EdgeImplements, graph.EdgeImports)
	require.NoError(t, err)
	batch, err := s.ReadImpactEdges(t.Context(), []string{"a", "z#param:x"}, graph.ImpactEdgeQuery{Limit: 100, ScanLimit: 10})
	require.NoError(t, err)
	require.True(t, batch.Truncated)
	require.Len(t, batch.Rows["a"], 2)
	var from []string
	for _, e := range batch.Rows["z#param:x"] {
		from = append(from, e.From)
	}
	require.Equal(t, []string{"r0", "r1", "r2"}, from)
}

func TestReadImpactEdgesSQLiteLimitCutSkipsLostCallers(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "lost.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var edges []*graph.Edge
	for i := range 10 {
		n := strconv.Itoa(i)
		edges = append(edges, &graph.Edge{From: "r" + n, To: "z", Kind: graph.EdgeReferences}, &graph.Edge{From: "lost" + n, To: "z", Kind: graph.EdgeCalls})
	}
	s.AddBatch(nil, edges)
	_, err = s.writerDB.Exec(`DELETE FROM symbol_ids WHERE text LIKE 'lost%'`)
	require.NoError(t, err)
	batch, err := s.ReadImpactEdges(t.Context(), []string{"z"}, graph.ImpactEdgeQuery{Limit: 5, ScanLimit: 100})
	require.NoError(t, err)
	require.True(t, batch.Truncated)
	var from []string
	for _, e := range batch.Rows["z"] {
		from = append(from, e.From)
	}
	require.Equal(t, []string{"r0", "r1", "r2", "r3", "r4"}, from)
}

func TestReadImpactEdgesSQLiteCountsTheCutAnchorOnce(t *testing.T) {
	var edges []*graph.Edge
	for i := range 60 {
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("c%02d", i), To: "a", Kind: graph.EdgeCalls}, &graph.Edge{From: fmt.Sprintf("c%02d", i), To: "b", Kind: graph.EdgeCalls})
	}
	reversed := slices.Clone(edges)
	slices.Reverse(reversed)
	for _, tc := range []struct {
		name                 string
		limit, scan, scanned int
		hideUntil            string
		want                 int
	}{
		{name: "limit under a mask", limit: 65, scan: 100, hideUntil: "c51", want: 60, scanned: 100},
		{name: "limit without a mask", limit: 65, scan: 100, want: 65, scanned: 66},
		{name: "scan limit", limit: 100, scan: 70, want: 70, scanned: 70},
		{name: "limit at the end of an anchor", limit: 60, scan: 100, want: 60, scanned: 61},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, rows := range [][]*graph.Edge{edges, reversed} {
				s, err := Open(filepath.Join(t.TempDir(), "count.sqlite"))
				require.NoError(t, err)
				s.AddBatch(nil, rows)
				q := graph.ImpactEdgeQuery{Limit: tc.limit, ScanLimit: tc.scan}
				if tc.hideUntil != "" {
					q = q.WithVisibility(func(ctx context.Context, rows []*graph.Edge) ([]*graph.Edge, error) {
						return slices.DeleteFunc(rows, func(e *graph.Edge) bool { return e.To == "b" && e.From < tc.hideUntil }), ctx.Err()
					})
				}
				batch, err := s.ReadImpactEdges(t.Context(), []string{"b", "a"}, q)
				require.NoError(t, err)
				require.NoError(t, s.Close())
				require.True(t, batch.Truncated)
				require.LessOrEqual(t, batch.Scanned, tc.scan)
				require.Equal(t, tc.scanned, batch.Scanned)
				require.Equal(t, tc.want, len(batch.Rows["a"])+len(batch.Rows["b"]))
			}
		})
	}
}

func TestReadImpactEdgesSQLiteUnorderedDoesNotRevisitCutAnchor(t *testing.T) {
	s, _ := openTempStore(t)
	s.AddBatch(nil, []*graph.Edge{
		{From: "c", To: "seed", Kind: graph.EdgeCalls},
		{From: "a", To: "seed", Kind: graph.EdgeCalls},
		{From: "b", To: "seed", Kind: graph.EdgeCalls},
	})
	seen := 0
	q := graph.ImpactEdgeQuery{Limit: 2, ScanLimit: 2, Unordered: true}
	q = q.WithVisibility(func(_ context.Context, edges []*graph.Edge) ([]*graph.Edge, error) {
		seen += len(edges)
		return edges, nil
	})
	batch, err := s.ReadImpactEdges(t.Context(), []string{"seed"}, q)
	require.NoError(t, err)
	require.True(t, batch.Truncated)
	require.Equal(t, 2, batch.Scanned)
	require.Equal(t, 2, seen, "the cut anchor must not be read and masked again in caller order")

	q.Limit, q.ScanLimit = 4, 4
	batch, err = s.ReadImpactEdges(t.Context(), []string{"seed"}, q)
	require.NoError(t, err)
	require.False(t, batch.Truncated)
	var callers []string
	for _, edge := range batch.Rows["seed"] {
		callers = append(callers, edge.From)
	}
	require.ElementsMatch(t, []string{"a", "b", "c"}, callers)
}
