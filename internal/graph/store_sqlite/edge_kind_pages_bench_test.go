//go:build !windows

package store_sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// edgeKindReadersBenchStore is BenchmarkEdgeKindReaders' fixture.
func edgeKindReadersBenchStore(b *testing.B) (s *Store, perGeneration, generations int, layer int64) {
	perGeneration = benchEnvInt(b, "GORTEX_BENCH_EDGE_SCAN_EDGES", 100000, 1000)
	generations = benchEnvInt(b, "GORTEX_BENCH_EDGE_SCAN_GENERATIONS", 8, 2)
	layer = 1000
	s, err := Open(filepath.Join(b.TempDir(), "edge_kind_readers.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	const chunk = 2000
	for start := 0; start < perGeneration; start += chunk {
		for g := range generations {
			edges := make([]*graph.Edge, 0, chunk)
			for i := start; i < min(start+chunk, perGeneration); i++ {
				edges = append(edges, edgeKindBenchEdge(i, "repo"))
			}
			if err := s.AtGeneration(int64(g)).AddBatchChecked(nil, edges); err != nil {
				b.Fatal(err)
			}
		}
	}
	var wt []*graph.Edge
	for i := range 250 {
		wt = append(wt, edgeKindBenchEdge(i, "wt"))
	}
	if err := s.AtGeneration(layer).AddBatchChecked(nil, wt); err != nil {
		b.Fatal(err)
	}
	if _, err := s.writerDB.Exec(`ANALYZE`); err != nil {
		b.Fatal(err)
	}
	recycleStatsReadPool(s.db, s.writerDB)
	b.Logf("fixture: %d edges x %d generations + a 250-edge layer", perGeneration, generations)
	return s, perGeneration, generations, layer
}

// edgeKindBenchEdge is edge i of a generation: one in five a call, twenty
// to a file.
func edgeKindBenchEdge(i int, prefix string) *graph.Edge {
	kind := graph.EdgeReferences
	if i%5 == 0 {
		kind = graph.EdgeCalls
	}
	file := fmt.Sprintf("%s/f%05d.go", prefix, i/20)
	return &graph.Edge{From: fmt.Sprintf("%s::s%d", file, i), To: fmt.Sprintf("%s::t%d", file, i+1),
		Kind: kind, FilePath: file, Line: i, Meta: map[string]any{"via": "bench"}}
}

// Run with -run '^$' -bench BenchmarkEdgeKindReaders -benchtime=5x.
// GORTEX_BENCH_EDGE_SCAN_EDGES sizes each whole generation (default 100000
// edges, one in five a call) and GORTEX_BENCH_EDGE_SCAN_GENERATIONS their
// number (default 8, written interleaved); generation 1000 is a 50-edge
// worktree layer. Each reader runs its previous single statement and its
// current pages alternately on the same store. max-read-ms is the longest
// single read statement of a call: for a statement that streams while the
// caller consumes it, the whole call; for one that materializes its rows
// first (and for every page), the longest wait before a row reaches the
// caller.
func BenchmarkEdgeKindReaders(b *testing.B) {
	s, perGeneration, generations, layer := edgeKindReadersBenchStore(b)

	// Each form calls row once per row it hands to the caller.
	type form func(row func()) int
	previousLight := func(h *Store) form {
		return func(row func()) int {
			read := h.newEdgeReader()
			rows, err := h.db.Query(read.sql(edgesLightSnapshotSQL(1)), string(graph.EdgeCalls), h.viewGen)
			if err != nil {
				b.Fatal(err)
			}
			n := 0
			for rows.Next() {
				if e, err := read.scanLight(rows); err != nil || e == nil {
					b.Fatal(err)
				}
				row()
				n++
			}
			if err := rows.Err(); err != nil {
				b.Fatal(err)
			}
			_ = rows.Close()
			return n
		}
	}
	previousMaterialized := func(query string, args ...any) form {
		return func(row func()) int {
			out := s.queryEdgesSQL(query, args...)
			for range out {
				row()
			}
			return len(out)
		}
	}
	seq := func(read func() func(func(*graph.Edge) bool)) form {
		return func(row func()) int {
			n := 0
			read()(func(*graph.Edge) bool { row(); n++; return true })
			return n
		}
	}
	previousCensus := func(row func()) int {
		rows, err := s.db.Query(`SELECT `+edgeFromText+`, `+edgeToText+`, `+edgeFileText+`, line, meta FROM edges INDEXED BY edges_by_kind
WHERE kind = ? AND view_gen = ? ORDER BY id`, string(graph.EdgeCalls), int64(0))
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for rows.Next() {
			out := graph.FrameworkCensusEdge{EdgeIdentity: graph.EdgeIdentity{Kind: graph.EdgeCalls}}
			var meta []byte
			if err := rows.Scan(&out.From, &out.To, &out.FilePath, &out.Line, &meta); err != nil {
				b.Fatal(err)
			}
			if err := decodeFrameworkCensusMeta(graph.EdgeCalls, meta, &out); err != nil {
				b.Fatal(err)
			}
			row()
			n++
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		_ = rows.Close()
		return n
	}
	currentCensus := func(row func()) int {
		n := 0
		for range s.FrameworkCensusEdgesSeq(graph.EdgeCalls) {
			row()
			n++
		}
		return n
	}
	root := int64(generations - 1)
	byKindSQL := `SELECT ` + lookupEdgeCols + ` FROM edges INDEXED BY edges_by_kind WHERE kind = ? AND view_gen = ?`
	cases := []struct {
		name     string
		want     int
		previous form
		streams  bool // the previous statement stays open while the caller consumes rows
		current  form
	}{
		{"EdgesByKind/base", perGeneration / 5, previousMaterialized(byKindSQL, string(graph.EdgeCalls), int64(0)), false,
			seq(func() func(func(*graph.Edge) bool) { return s.EdgesByKind(graph.EdgeCalls) })},
		{"EdgesByKind/root", perGeneration / 5, previousMaterialized(byKindSQL, string(graph.EdgeCalls), root), false,
			seq(func() func(func(*graph.Edge) bool) { return s.AtGeneration(root).EdgesByKind(graph.EdgeCalls) })},
		{"EdgesByKind/layer", 50, previousMaterialized(`SELECT `+lookupEdgeCols+` FROM edges INDEXED BY edges_by_generation
WHERE view_gen > 0 AND view_gen = ? AND kind = ?`, int64(layer), string(graph.EdgeCalls)), false,
			seq(func() func(func(*graph.Edge) bool) { return s.AtGeneration(layer).EdgesByKind(graph.EdgeCalls) })},
		{"EdgesLightSeq/base", perGeneration / 5, previousLight(s), true,
			seq(func() func(func(*graph.Edge) bool) { return s.EdgesLightSeq(graph.EdgeCalls) })},
		{"EdgesLightSeq/layer", 50, previousLight(s.AtGeneration(layer)), true,
			seq(func() func(func(*graph.Edge) bool) { return s.AtGeneration(layer).EdgesLightSeq(graph.EdgeCalls) })},
		{"FrameworkCensus/base", perGeneration / 5, previousCensus, true, currentCensus},
	}
	for _, c := range cases {
		for round := range 2 {
			for _, f := range []struct {
				name    string
				run     form
				streams bool
			}{{"previous", c.previous, c.streams}, {"current", c.current, false}} {
				b.Run(fmt.Sprintf("%s/%s/round%d", c.name, f.name, round), func(b *testing.B) {
					var longest time.Duration
					start := processCPU()
					for range b.N {
						began := time.Now()
						last := began
						got := f.run(func() {
							now := time.Now()
							longest = max(longest, now.Sub(last))
							last = now
						})
						if f.streams {
							longest = max(longest, time.Since(began))
						}
						if got != c.want {
							b.Fatalf("rows = %d, want %d", got, c.want)
						}
					}
					b.ReportMetric(float64(processCPU()-start)/float64(b.N)/1e6, "cpu-ms/op")
					b.ReportMetric(float64(longest.Microseconds())/1e3, "max-read-ms")
				})
			}
		}
	}
}
