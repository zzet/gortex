package store_sqlite

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The edges of a source that stand on one line come as its file states them, whichever of their
// targets another file named first.
func TestSourceEdgesComeAsStated(t *testing.T) {
	const statement, name = "unresolved::import::@app/shared", "unresolved::import::@app/shared::frame"
	for _, first := range []string{statement, name} {
		t.Run(first, func(t *testing.T) {
			s := openEdgeTextStore(t)
			require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{{From: "a.ts", To: first, Kind: graph.EdgeImports, FilePath: "a.ts", Line: 1}}))
			edge := func(line int, kind graph.EdgeKind, to string) *graph.Edge {
				return &graph.Edge{From: "b.ts", To: to, Kind: kind, FilePath: "b.ts", Line: line}
			}
			bindings := edge(2, graph.EdgeImports, statement)
			bindings.Meta = map[string]any{graph.ImportBindingsMeta: "frame"}
			require.NoError(t, s.AddBatchChecked(nil, []*graph.Edge{
				bindings, edge(2, graph.EdgeImports, name), edge(2, graph.EdgeCalls, statement), edge(2, graph.EdgeCalls, name), edge(1, graph.EdgeCalls, name),
				{From: "a.ts", To: "b.ts", Kind: graph.EdgeCalls, FilePath: "a.ts", Line: 1},
			}))
			places := func(edges []*graph.Edge) (out []sqliteReindexKey) {
				for _, e := range edges {
					out = append(out, sqliteReindexKey{toID: e.To, kind: string(e.Kind), line: e.Line})
				}
				return out
			}
			want := []sqliteReindexKey{{toID: name, kind: "calls", line: 1}, {toID: statement, kind: "calls", line: 2}, {toID: name, kind: "calls", line: 2},
				{toID: statement, kind: "imports", line: 2}, {toID: name, kind: "imports", line: 2}}
			held := s.GetOutEdgesByNodeIDs([]string{"b.ts", "a.ts"})
			require.Equal(t, want, places(held["b.ts"]))
			other := []sqliteReindexKey{{toID: "b.ts", kind: "calls", line: 1}, {toID: first, kind: "imports", line: 1}}
			require.Equal(t, other, places(held["a.ts"]))
			calls, err := s.GetCallReferenceOutEdgesContext(t.Context(), []string{"b.ts", "a.ts"})
			require.NoError(t, err)
			require.Equal(t, [][]sqliteReindexKey{want[:3], other[:1]}, [][]sqliteReindexKey{places(calls["b.ts"]), places(calls["a.ts"])})

			// Without the index, the rows of one source can stand between those of the other.
			read := s.newEdgeReader()
			rows, err := s.db.QueryContext(t.Context(), read.sql(`SELECT `+edgesOfSource.lookupCols()+` FROM edges ORDER BY id`))
			require.NoError(t, err)
			mixed := map[string][]*graph.Edge{}
			require.NoError(t, read.sources(rows, mixed))
			require.Equal(t, [][]sqliteReindexKey{want, other}, [][]sqliteReindexKey{places(mixed["b.ts"]), places(mixed["a.ts"])})

			// Both imports move to one place. The first keeps the row, and with it the imported names.
			var moves []graph.EdgeReindex
			for _, e := range slices.DeleteFunc(held["b.ts"], func(e *graph.Edge) bool { return e.Kind != graph.EdgeImports }) {
				moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: e.To})
				e.To = "shared/index.js"
			}
			s.ReindexEdges(moves)
			left := s.GetInEdges("shared/index.js")
			require.Len(t, left, 1)
			require.Equal(t, "frame", left[0].Meta[graph.ImportBindingsMeta])
		})
	}
}

// A source with many edges on many lines, two of them on each. In half of the lines the targets
// have their keys the other way round.
func BenchmarkGetOutEdgesByNodeIDsOfALargeSource(b *testing.B) {
	s := openEdgeTextStore(b)
	var early, edges []*graph.Edge
	for line := range 500 {
		x, y := "x.go::X"+string(rune('a'+line%26))+string(rune('a'+line/26)), "y.go::Y"+string(rune('a'+line%26))+string(rune('a'+line/26))
		if line%2 == 0 {
			early = append(early, &graph.Edge{From: "early.go", To: y, Kind: graph.EdgeCalls, FilePath: "early.go", Line: line})
		}
		for _, to := range []string{x, y} {
			edges = append(edges, &graph.Edge{From: "big.go::Big", To: to, Kind: graph.EdgeCalls, FilePath: "big.go", Line: line, Origin: graph.OriginASTResolved,
				Meta: map[string]any{"resolution": "import_binding"}})
		}
	}
	require.NoError(b, s.AddBatchChecked(nil, early))
	require.NoError(b, s.AddBatchChecked(nil, edges))
	b.ReportAllocs()
	for b.Loop() {
		if got := s.GetOutEdgesByNodeIDs([]string{"big.go::Big"}); len(got["big.go::Big"]) != 1000 {
			b.Fatal(len(got["big.go::Big"]))
		}
	}
}
