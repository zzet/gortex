//go:build !windows

package store_sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// previousEdgeKindScan is ScanEdgesByKindsBatched before row-id windows:
// every page holds the writer gate and reads on the writer connection from
// the cursor to the high-water mark until it has batchSize rows.
func previousEdgeKindScan(s *Store, kinds []string, batchSize int, yield func([]*graph.Edge) bool) {
	highWater, ok := s.edgeKindHighWater(kinds)
	if !ok {
		return
	}
	query := `SELECT id, from_id, to_id, kind, file_path, line,
	       confidence, confidence_label, origin, tier, cross_repo,
	       meta, resolve_terminal, resolve_terminal_reason, semantic_source
	FROM edges_text NOT INDEXED
	WHERE id > ? AND id <= ? AND kind IN (` + inPlaceholders(len(kinds)) + `) AND view_gen = ?
	ORDER BY id
	LIMIT ?`
	var after int64
	for after < highWater {
		args := append([]any{after, highWater}, toAnyArgs(kinds)...)
		args = append(args, s.viewGen, batchSize)
		s.writeMu.Lock()
		rows, err := s.queryActiveWriteLocked(context.Background(), query, args...)
		if err != nil {
			s.writeMu.Unlock()
			panic(err)
		}
		var edges []*graph.Edge
		next := after
		for rows.Next() {
			id, edge, err := scanBatchedEdge(rows)
			if err != nil {
				panic(err)
			}
			next = max(next, id)
			edges = append(edges, edge)
		}
		err = rows.Err()
		_ = rows.Close()
		s.writeMu.Unlock()
		if err != nil {
			panic(err)
		}
		if len(edges) == 0 || next <= after {
			return
		}
		after = next
		if !yield(edges) {
			return
		}
	}
}

// Run with -run '^$' -bench BenchmarkBatchedEdgeKindScan -benchtime=3x.
// GORTEX_BENCH_EDGE_SCAN_EDGES sizes each generation (default 100000 edges,
// one in 500 of the scanned kind) and GORTEX_BENCH_EDGE_SCAN_GENERATIONS the
// number of generations written interleaved in file-sized chunks (default 8).
// max-page-ms is the longest wait between two batches, which for the previous
// form is also how long a writer waits for the gate.
func BenchmarkBatchedEdgeKindScan(b *testing.B) {
	perGeneration := benchEnvInt(b, "GORTEX_BENCH_EDGE_SCAN_EDGES", 100000, 1000)
	generations := benchEnvInt(b, "GORTEX_BENCH_EDGE_SCAN_GENERATIONS", 8, 1)
	s, err := Open(filepath.Join(b.TempDir(), "edge_scan.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	const chunk = 2000
	for start := 0; start < perGeneration; start += chunk {
		for g := range generations {
			edges := make([]*graph.Edge, 0, chunk)
			for i := start; i < min(start+chunk, perGeneration); i++ {
				kind := graph.EdgeReferences
				if i%500 == 0 {
					kind = graph.EdgeCalls
				}
				file := fmt.Sprintf("repo/f%05d.go", i/20)
				edges = append(edges, &graph.Edge{From: fmt.Sprintf("%s::s%d", file, i), To: fmt.Sprintf("unresolved::T%d", i),
					Kind: kind, FilePath: file, Line: i})
			}
			if err := s.AtGeneration(int64(g)).AddBatchChecked(nil, edges); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Logf("fixture: %d edges x %d generations", perGeneration, generations)
	kinds := []string{string(graph.EdgeCalls)}
	want := (perGeneration + 499) / 500
	for _, gen := range []int64{0, int64(generations - 1)} {
		h := s.AtGeneration(gen)
		for round := range 2 {
			for _, form := range []struct {
				name string
				scan func(func([]*graph.Edge) bool)
			}{
				{"previous", func(y func([]*graph.Edge) bool) { previousEdgeKindScan(h, kinds, 1000, y) }},
				{"current", func(y func([]*graph.Edge) bool) {
					h.ScanEdgesByKindsBatched([]graph.EdgeKind{graph.EdgeCalls}, 1000, y)
				}},
			} {
				b.Run(fmt.Sprintf("gen%d/%s/round%d", gen, form.name, round), func(b *testing.B) {
					var longest time.Duration
					start := processCPU()
					for range b.N {
						got := 0
						last := time.Now()
						form.scan(func(batch []*graph.Edge) bool {
							longest = max(longest, time.Since(last))
							got += len(batch)
							last = time.Now()
							return true
						})
						longest = max(longest, time.Since(last))
						if got != want {
							b.Fatalf("edges = %d, want %d", got, want)
						}
					}
					b.ReportMetric(float64(processCPU()-start)/float64(b.N)/1e6, "cpu-ms/op")
					b.ReportMetric(float64(longest.Microseconds())/1e3, "max-page-ms")
				})
			}
		}
	}
}
