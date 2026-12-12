//go:build !windows

package store_sqlite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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
			rows, err := h.db.Query(edgesLightSnapshotSQL(1, h.viewGen), string(graph.EdgeCalls), h.viewGen)
			if err != nil {
				b.Fatal(err)
			}
			n := 0
			for rows.Next() {
				if e, err := h.scanEdgeLight(rows); err != nil || e == nil {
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
		rows, err := s.db.Query(`SELECT from_id, to_id, file_path, line, meta FROM edges INDEXED BY edges_by_kind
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
	byKindSQL := `SELECT ` + lookupEdgeCols + ` FROM edges WHERE kind = ? AND +view_gen = ?`
	cases := []struct {
		name     string
		want     int
		previous form
		streams  bool // the previous statement stays open while the caller consumes rows
		current  form
	}{
		{"EdgesByKind/base", perGeneration / 5, previousMaterialized(byKindSQL, string(graph.EdgeCalls), int64(0)), false,
			seq(func() func(func(*graph.Edge) bool) { return s.EdgesByKind(graph.EdgeCalls) })},
		{"EdgesByKindKindFirst/root", perGeneration / 5, previousMaterialized(byKindSQL, string(graph.EdgeCalls), root), false,
			seq(func() func(func(*graph.Edge) bool) { return s.AtGeneration(root).EdgesByKindKindFirst(graph.EdgeCalls) })},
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

// BenchmarkKindGenerationIndex measures edges_by_kind_generation on the
// BenchmarkEdgeKindReaders fixture. Run with -run '^$' -bench
// BenchmarkKindGenerationIndex -benchtime=3x.
//
//   - readers/<reader>/<without|with>: each paged reader without the index
//     and with it, alternately, two rounds;
//   - build: the CREATE INDEX with its statistics row (build-ms) and the
//     pages it takes (index-mb);
//   - ingest/<without|with>: eight 20000-edge generations written into a
//     fresh store without and with the index (ingest-us/edge), alternately,
//     two rounds.
func BenchmarkKindGenerationIndex(b *testing.B) {
	s, perGeneration, generations, layer := edgeKindReadersBenchStore(b)
	root := s.AtGeneration(int64(generations - 1))
	setIndex := func(on bool) {
		var err error
		if on {
			err = s.createLazyIndex(b.Context(), edgesByKindGenerationIndexName, edgesByKindGenerationIndexDDL)
		} else {
			_, err = s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByKindGenerationIndexName)
		}
		if err != nil {
			b.Fatal(err)
		}
		s.forgetKindGenerationIndex()
		recycleStatsReadPool(s.db, s.writerDB)
	}
	count := func(seq func(func(*graph.Edge) bool)) int {
		n := 0
		seq(func(*graph.Edge) bool { n++; return true })
		return n
	}
	readers := []struct {
		name string
		want int
		read func() int
	}{
		{"EdgesByKind/base", perGeneration / 5, func() int { return count(s.EdgesByKind(graph.EdgeCalls)) }},
		{"EdgesByKindKindFirst/root", perGeneration / 5, func() int { return count(root.EdgesByKindKindFirst(graph.EdgeCalls)) }},
		{"EdgesLightSeq/base", perGeneration / 5, func() int { return count(s.EdgesLightSeq(graph.EdgeCalls)) }},
		{"FrameworkCensus/base", perGeneration / 5, func() int {
			n := 0
			for range s.FrameworkCensusEdgesSeq(graph.EdgeCalls) {
				n++
			}
			return n
		}},
		{"EdgesByKind/layer", 50, func() int { return count(s.AtGeneration(layer).EdgesByKind(graph.EdgeCalls)) }},
	}
	for _, r := range readers {
		for round := range 2 {
			for _, on := range []bool{false, true} {
				name := map[bool]string{false: "without", true: "with"}[on]
				b.Run(fmt.Sprintf("readers/%s/%s/round%d", r.name, name, round), func(b *testing.B) {
					setIndex(on)
					start := processCPU()
					began := time.Now()
					for range b.N {
						if got := r.read(); got != r.want {
							b.Fatalf("rows = %d, want %d", got, r.want)
						}
					}
					b.ReportMetric(float64(processCPU()-start)/float64(b.N)/1e6, "cpu-ms/op")
					b.ReportMetric(float64(time.Since(began).Microseconds())/float64(b.N)/1e3, "wall-ms/op")
				})
			}
		}
	}
	pragma := func(name string) int64 {
		var v int64
		if err := s.writerDB.QueryRow(`PRAGMA ` + name).Scan(&v); err != nil {
			b.Fatal(err)
		}
		return v
	}
	b.Run("build", func(b *testing.B) {
		var took time.Duration
		var pages int64
		for range b.N {
			setIndex(false)
			used, free := pragma("page_count"), pragma("freelist_count")
			began := time.Now()
			setIndex(true)
			took += time.Since(began)
			pages += (pragma("page_count") - used) + (free - pragma("freelist_count"))
		}
		b.ReportMetric(float64(took.Microseconds())/float64(b.N)/1e3, "build-ms")
		b.ReportMetric(float64(pages*pragma("page_size"))/float64(b.N)/(1<<20), "index-mb")
	})
	// Ingest into a fresh store each time: written into the fixture store the
	// cost grows with each generation added, which hides the index's share.
	const ingest, ingestGenerations = 20000, 8
	for round := range 2 {
		for _, on := range []bool{false, true} {
			name := map[bool]string{false: "without", true: "with"}[on]
			b.Run(fmt.Sprintf("ingest/%s/round%d", name, round), func(b *testing.B) {
				var took time.Duration
				for range b.N {
					fresh, err := Open(filepath.Join(b.TempDir(), "ingest.sqlite"))
					if err != nil {
						b.Fatal(err)
					}
					fresh.stopCheckpointLoop()
					fresh.stopMaintenanceLane()
					if on {
						if _, err := fresh.writerDB.Exec(edgesByKindGenerationIndexDDL); err != nil {
							b.Fatal(err)
						}
					}
					for g := range ingestGenerations {
						edges := make([]*graph.Edge, 0, ingest)
						for i := range ingest {
							edges = append(edges, edgeKindBenchEdge(i, "ingest"))
						}
						began := time.Now()
						if err := fresh.AtGeneration(int64(g)).AddBatchChecked(nil, edges); err != nil {
							b.Fatal(err)
						}
						took += time.Since(began)
					}
					_ = fresh.Close()
				}
				b.ReportMetric(float64(took.Microseconds())/float64(b.N*ingest*ingestGenerations), "ingest-us/edge")
			})
		}
	}
}

// TestMeasureKindGenerationIndexBuild times the first lazy build of
// edges_by_kind_generation on a multi-million-edge store (elapsed time, how
// long a concurrent write waits behind it, peak -wal size, and index size).
// Set GORTEX_MEASURE_KIND_INDEX_EDGES (e.g. 3000000) to run.
func TestMeasureKindGenerationIndexBuild(t *testing.T) {
	totalEdges, _ := strconv.Atoi(os.Getenv("GORTEX_MEASURE_KIND_INDEX_EDGES"))
	if totalEdges <= 0 {
		t.Skip("set GORTEX_MEASURE_KIND_INDEX_EDGES to the edge count to measure")
	}
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	s, err := Open(filepath.Join(t.TempDir(), "measure_kind_index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()

	// Seed totalEdges across 8 generations with realistic kinds and metadata.
	// Insert via SQLite recursive CTE so seeding several million edges takes
	// seconds rather than minutes of per-row CGO calls.
	seedStart := time.Now()
	const generations = 8
	metaJSON := `{"via":"member","receiver_type":"Service","confidence_src":"ast"}`
	if metaBytes, _ := strconv.Atoi(os.Getenv("GORTEX_MEASURE_KIND_INDEX_META_BYTES")); metaBytes > len(metaJSON) {
		pad := metaBytes - len(metaJSON) - len(`,"detail":""`)
		if pad > 0 {
			metaJSON = metaJSON[:len(metaJSON)-1] + `,"detail":"` + strings.Repeat("x", pad) + `"}`
		}
	}
	if _, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByKindGenerationIndexName); err != nil {
		t.Fatal(err)
	}
	s.forgetKindGenerationIndex()
	if _, err := s.writerDB.Exec(`PRAGMA synchronous = OFF`); err != nil {
		t.Fatal(err)
	}
	// Drop secondary indexes during seed to keep fixture setup fast; recreate
	// only edges_by_generation and edges_by_kind before measuring (the other
	// secondary indexes do not affect CREATE INDEX edges_by_kind_generation).
	dropIdx := []string{
		"edges_by_from", "edges_by_from_line", "edges_by_from_line_kind",
		"edges_by_to", "edges_by_js_module", "edges_by_kind", "edges_by_file",
		"edges_by_generation", "edges_by_file_generation",
	}
	for _, idx := range dropIdx {
		if _, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + idx); err != nil {
			t.Fatal(err)
		}
	}
	const seedBatch = 500_000
	for start := 0; start < totalEdges; start += seedBatch {
		end := min(start+seedBatch, totalEdges)
		_, err := s.writerDB.Exec(`
WITH RECURSIVE cnt(i) AS (
	SELECT ?
	UNION ALL
	SELECT i + 1 FROM cnt WHERE i + 1 < ?
)
INSERT INTO edges(from_id, to_id, kind, file_path, line, meta, view_gen)
SELECT
	'repo/pkg/f' || (i % 2000) || '.go::fn' || i,
	'repo/pkg/t' || ((i * 7) % 2000) || '.go::sym' || (i % 50000),
	CASE i % 5
		WHEN 0 THEN 'CALLS'
		WHEN 1 THEN 'REFERENCES'
		WHEN 2 THEN 'IMPORTS'
		WHEN 3 THEN 'MEMBER_OF'
		ELSE 'IMPLEMENTS'
	END,
	'repo/pkg/f' || (i % 2000) || '.go',
	(i % 500) + 1,
	?,
	i % ?
FROM cnt`, start, end, metaJSON, generations)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.writerDB.Exec(edgesByGenerationIndexDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writerDB.Exec(`CREATE INDEX IF NOT EXISTS edges_by_kind ON edges(kind)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writerDB.Exec(`PRAGMA synchronous = NORMAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writerDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture: %d edges across %d generations seeded in %s", totalEdges, generations, time.Since(seedStart).Round(time.Millisecond))

	pragma := func(name string) int64 {
		var v int64
		if err := s.writerDB.QueryRow(`PRAGMA ` + name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	pageSize := pragma("page_size")
	beforeUsed, beforeFree := pragma("page_count"), pragma("freelist_count")
	walPath := s.dbPath + "-wal"
	var walPeak atomic.Int64
	walPeak.Store(walFileSize(walPath))

	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if sz := walFileSize(walPath); sz > walPeak.Load() {
				walPeak.Store(sz)
			}
			select {
			case <-stopPoll:
				return
			case <-ticker.C:
			}
		}
	}()

	// Phase 1: measure an uninterrupted build (elapsed, WAL peak, index size).
	buildStart := time.Now()
	if err := s.buildKindGenerationIndexOnce(context.Background()); err != nil {
		close(stopPoll)
		<-pollDone
		t.Fatalf("buildKindGenerationIndexOnce: %v", err)
	}
	elapsed := time.Since(buildStart)
	if sz := walFileSize(walPath); sz > walPeak.Load() {
		walPeak.Store(sz)
	}
	close(stopPoll)
	<-pollDone

	afterUsed, afterFree := pragma("page_count"), pragma("freelist_count")
	indexBytes := ((afterUsed - beforeUsed) + (beforeFree - afterFree)) * pageSize
	dbBytes := beforeUsed * pageSize

	// Phase 2: drop the index, start rebuilding, and measure how long an
	// arriving interactive write waits before the build yields and rolls back.
	if _, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByKindGenerationIndexName); err != nil {
		t.Fatal(err)
	}
	s.forgetKindGenerationIndex()
	yieldErrCh := make(chan error, 1)
	go func() {
		yieldErrCh <- s.buildKindGenerationIndexOnce(context.Background())
	}()
	for !s.writeMu.held() {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let CREATE INDEX get underway before the edit arrives
	wStart := time.Now()
	if err := s.AddBatchChecked([]*graph.Node{{
		ID: "repo/edit.go::Edited", Name: "Edited", Kind: graph.KindFunction,
		FilePath: "repo/edit.go", StartLine: 1, RepoPrefix: "repo",
	}}, nil); err != nil {
		t.Fatalf("concurrent write failed: %v", err)
	}
	writeWait := time.Since(wStart)
	yieldErr := <-yieldErrCh
	if !errors.Is(yieldErr, errLazyIndexYielded) {
		t.Fatalf("expected build to yield to arriving write, got: %v", yieldErr)
	}

	t.Logf("edges=%d meta_bytes=%d db_before_mib=%.1f elapsed=%s yielded_write_wait=%s wal_peak_mib=%.1f index_mib=%.1f",
		totalEdges, len(metaJSON), float64(dbBytes)/(1<<20), elapsed.Round(time.Millisecond), writeWait.Round(time.Millisecond),
		float64(walPeak.Load())/(1<<20), float64(indexBytes)/(1<<20))
}
