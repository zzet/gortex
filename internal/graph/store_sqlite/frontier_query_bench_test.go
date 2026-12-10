package store_sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// Run with -run '^$' -bench BenchmarkFrontierQueryPlans -benchtime=1x.
// GORTEX_BENCH_FRONTIER_QUERY_FILES sizes the large repository (default 5000
// files, 20 symbols each, 8 edges per symbol, two generations: 1.6M edges).
// Each case runs the previous query form and the pinned one on the same store,
// with no planner statistics and with the statistics the open-time repair
// writes. Fixture construction is outside the timer.
func BenchmarkFrontierQueryPlans(b *testing.B) {
	fileCount := 5000
	if value := os.Getenv("GORTEX_BENCH_FRONTIER_QUERY_FILES"); value != "" {
		var err error
		fileCount, err = strconv.Atoi(value)
		if err != nil || fileCount < 1 {
			b.Fatal("GORTEX_BENCH_FRONTIER_QUERY_FILES must be a positive integer")
		}
	}
	s, err := Open(filepath.Join(b.TempDir(), "frontier_query.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	const perFile = 20
	var nodes []*graph.Node
	var edges []*graph.Edge
	var owners []string
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeCalls, graph.EdgeImplements, graph.EdgeExtends,
		graph.EdgeReferences, graph.EdgeImports, graph.EdgeMemberOf}
	for f := range fileCount {
		file := fmt.Sprintf("big/f%05d.go", f)
		for n := range perFile {
			id := fmt.Sprintf("%s::s%02d", file, n)
			nodes = append(nodes, &graph.Node{ID: id, Name: fmt.Sprintf("s%02d", n), Kind: graph.KindFunction,
				FilePath: file, RepoPrefix: "big", Language: "go"})
			for k, kind := range kinds {
				edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("big/f%05d.go::s%02d", (f+k+1)%fileCount, n),
					Kind: kind, FilePath: file, Line: n*10 + k})
			}
			if n == 0 {
				contract := fmt.Sprintf("env::K%05d", f)
				nodes = append(nodes, &graph.Node{ID: contract, Name: contract, Kind: graph.KindContract,
					FilePath: file, RepoPrefix: "big"})
				edges = append(edges, &graph.Edge{From: id, To: contract, Kind: graph.EdgeProvides, FilePath: file, Line: 999})
				owners = append(owners, id)
			} else {
				edges = append(edges, &graph.Edge{From: id, To: "unresolved::x", Kind: graph.EdgeReads, FilePath: file, Line: 998})
			}
		}
	}
	// A small repository with a few cross-repository calls into the large one.
	for n := range 50 {
		id := fmt.Sprintf("small/f.go::s%02d", n)
		nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "small/f.go", RepoPrefix: "small"})
		edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("big/f%05d.go::s00", n%fileCount), Kind: graph.EdgeCalls,
			FilePath: "small/f.go", Line: n})
	}
	for _, generation := range []int64{0, 1} {
		if err := s.AtGeneration(generation).AddBatchChecked(nodes, edges); err != nil {
			b.Fatal(err)
		}
	}
	g := s.AtGeneration(1)
	b.Logf("fixture: %d nodes, %d edges per generation, 2 generations", len(nodes), len(edges))

	baseKinds := graph.BaseKindsForCrossRepo()
	closureKinds := []any{string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute)}
	type queryCase struct {
		name           string
		legacy, pinned func() (string, []any)
		wantRows       int
	}
	repoCase := func(repo string, want int) queryCase {
		return queryCase{
			name: "cross_repo_repo=" + repo,
			legacy: func() (string, []any) {
				return legacyCrossRepoRepoQuery(g.viewGen, baseKinds, []string{repo})
			},
			pinned: func() (string, []any) {
				q, args, _ := g.crossRepoCandidatesQuery(baseKinds, []string{repo}, nil, nil)
				return q, args
			},
			wantRows: want,
		}
	}
	closureCase := func(size int) queryCase {
		doomed, _ := projectionJSON(owners[:min(size, len(owners))])
		args := append([]any{doomed, g.viewGen}, closureKinds...)
		return queryCase{
			name:     fmt.Sprintf("contract_closure_ids=%d", size),
			legacy:   func() (string, []any) { return legacyContractFileEvictionClosureSQL, args },
			pinned:   func() (string, []any) { return contractFileEvictionClosureSQL, args },
			wantRows: min(size, len(owners)),
		}
	}
	cases := []queryCase{repoCase("new", 0), repoCase("small", 50), repoCase("big", 50), closureCase(2), closureCase(128)}

	for _, regime := range []string{"no_stats", "repaired_stats"} {
		if _, err := s.writerDB.Exec(`ANALYZE sqlite_schema; DELETE FROM sqlite_stat1`); err != nil {
			b.Fatal(err)
		}
		if regime == "repaired_stats" {
			if repaired, reason := healPlannerStats(s.writerDB); !repaired {
				b.Fatalf("repair statistics: %s", reason)
			}
		}
		if _, err := s.writerDB.Exec(`ANALYZE sqlite_schema`); err != nil {
			b.Fatal(err)
		}
		recycleStatsReadPool(s.db, s.writerDB)
		for _, c := range cases {
			for _, form := range []string{"legacy", "pinned"} {
				b.Run(regime+"/"+c.name+"/"+form, func(b *testing.B) {
					build := c.pinned
					if form == "legacy" {
						build = c.legacy
					}
					q, args := build()
					for range b.N {
						rows, err := s.db.Query(q, args...)
						if err != nil {
							b.Fatal(err)
						}
						count := 0
						for rows.Next() {
							count++
						}
						if err := rows.Err(); err != nil {
							b.Fatal(err)
						}
						_ = rows.Close()
						if count != c.wantRows {
							b.Fatalf("rows = %d, want %d", count, c.wantRows)
						}
					}
				})
			}
		}
	}
}
