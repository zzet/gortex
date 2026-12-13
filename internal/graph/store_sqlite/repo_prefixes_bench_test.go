//go:build !windows

package store_sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// previousRepoPrefixesSQL is the prefix read before the loose index scan: a
// DISTINCT over every nodes_by_repo_kind entry, filtered to the generation.
const previousRepoPrefixesSQL = `SELECT DISTINCT repo_prefix FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix <> '' AND view_gen = ?`

// Run with -run '^$' -bench BenchmarkRepoPrefixes -benchtime=5x.
// GORTEX_BENCH_REPO_PREFIX_ROWS sizes each repository (default 500 nodes per
// prefix, 200 prefixes) and GORTEX_BENCH_REPO_PREFIX_GENERATIONS the number of
// whole-corpus generations (default 8). One more generation holds a small
// layer of two prefixes, the shape of a worktree's own generation. Each case
// runs the previous query text and the store's RepoPrefixes alternately on the
// same store.
//
// The previous DISTINCT is fast only when SQLite's skip-ahead-distinct applies,
// which needs a sqlite_stat1 row showing many nodes_by_repo_kind entries per
// prefix. The cases run once with the statistics a repair writes and once
// with that row missing (a fresh, starved or partially refreshed store).
func BenchmarkRepoPrefixes(b *testing.B) {
	rows := benchEnvInt(b, "GORTEX_BENCH_REPO_PREFIX_ROWS", 500, 1)
	generations := benchEnvInt(b, "GORTEX_BENCH_REPO_PREFIX_GENERATIONS", 8, 1)
	const prefixCount = 200
	const smallGeneration = 1000
	s, want := newRepoPrefixBenchStore(b, prefixCount, rows, generations, smallGeneration)
	defer func() { _ = s.Close() }()
	previous := func(h *Store) []string {
		q, err := h.db.Query(previousRepoPrefixesSQL, h.viewGen)
		if err != nil {
			b.Fatal(err)
		}
		var out []string
		for q.Next() {
			var p string
			if err := q.Scan(&p); err != nil {
				b.Fatal(err)
			}
			out = append(out, p)
		}
		if err := q.Err(); err != nil {
			b.Fatal(err)
		}
		_ = q.Close()
		return out
	}
	for _, stats := range []struct {
		name  string
		apply func()
	}{
		{"repaired_stats", func() {}},
		{"no_repo_kind_stats", func() {
			if _, err := s.writerDB.Exec(`DELETE FROM sqlite_stat1 WHERE idx = 'nodes_by_repo_kind'`); err != nil {
				b.Fatal(err)
			}
			if _, err := s.writerDB.Exec(`ANALYZE sqlite_schema`); err != nil {
				b.Fatal(err)
			}
			recycleStatsReadPool(s.db, s.writerDB)
		}},
	} {
		stats.apply()
		for _, c := range []struct {
			name string
			gen  int64
		}{{"whole_generation", 0}, {"small_generation", smallGeneration}} {
			h := s.AtGeneration(c.gen)
			for round := range 2 {
				for _, form := range []struct {
					name string
					run  func() []string
				}{{"previous", func() []string { return previous(h) }}, {"current", h.RepoPrefixes}} {
					b.Run(fmt.Sprintf("%s/%s/%s/round%d", stats.name, c.name, form.name, round), func(b *testing.B) {
						start := processCPU()
						for range b.N {
							if got := form.run(); !slices.Equal(got, want[c.gen]) {
								b.Fatalf("prefixes = %d, want %d", len(got), len(want[c.gen]))
							}
						}
						b.ReportMetric(float64(processCPU()-start)/float64(b.N)/1e6, "cpu-ms/op")
					})
				}
			}
		}
	}
}

func benchEnvInt(b *testing.B, name string, fallback, least int) int {
	b.Helper()
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < least {
		b.Fatalf("%s must be an integer >= %d", name, least)
	}
	return n
}

// newRepoPrefixBenchStore writes prefixCount repositories of rows nodes each
// into generation 0, copies them into generations 1..generations-1, and adds a
// small generation holding a few nodes of the first and last prefix.
func newRepoPrefixBenchStore(b *testing.B, prefixCount, rows, generations int, small int64) (*Store, map[int64][]string) {
	b.Helper()
	s, err := Open(filepath.Join(b.TempDir(), "repo_prefixes.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	kinds := []graph.NodeKind{graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindVariable}
	var prefixes []string
	for p := range prefixCount {
		prefix := fmt.Sprintf("repo%04d", p)
		prefixes = append(prefixes, prefix)
		nodes := make([]*graph.Node, 0, rows)
		for n := range rows {
			file := fmt.Sprintf("%s/pkg%d/f%d.go", prefix, n%20, n/10)
			nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("%s::s%05d", file, n), Name: fmt.Sprintf("s%05d", n),
				Kind: kinds[n%len(kinds)], FilePath: file, RepoPrefix: prefix, Language: "go"})
		}
		if err := s.AddBatchChecked(nodes, nil); err != nil {
			b.Fatal(err)
		}
	}
	for g := 1; g < generations; g++ {
		if _, err := s.writerDB.Exec(`INSERT INTO nodes (id, view_gen, kind, name, file_path, repo_prefix, language)
SELECT id, ?, kind, name, file_path, repo_prefix, language FROM nodes WHERE view_gen = 0`, g); err != nil {
			b.Fatal(err)
		}
	}
	first, last := prefixes[0], prefixes[len(prefixes)-1]
	var layer []*graph.Node
	for _, prefix := range []string{first, last} {
		for n := range 5 {
			file := prefix + "/wt/f.go"
			layer = append(layer, &graph.Node{ID: fmt.Sprintf("%s::wt%d", file, n), Name: fmt.Sprintf("wt%d", n),
				Kind: graph.KindFunction, FilePath: file, RepoPrefix: prefix, Language: "go"})
		}
	}
	if err := s.AtGeneration(small).AddBatchChecked(layer, nil); err != nil {
		b.Fatal(err)
	}
	if repaired, reason := healPlannerStats(s.writerDB); !repaired {
		b.Fatalf("repair statistics: %s", reason)
	}
	if _, err := s.writerDB.Exec(`ANALYZE sqlite_schema`); err != nil {
		b.Fatal(err)
	}
	recycleStatsReadPool(s.db, s.writerDB)
	b.Logf("fixture: %d prefixes x %d nodes x %d generations + a %d-node generation", prefixCount, rows, generations, len(layer))
	return s, map[int64][]string{0: prefixes, small: {first, last}}
}
