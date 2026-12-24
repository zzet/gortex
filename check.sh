#!/bin/bash
# After a layer is built, its nodes and links are counted per repository. Which plans do the two counts get, and how long do they take, in a small
# layer of a store with a large project? HEAD~1 against v0.64.14, with statistics of the grown store, of the store while it was small, and with none.
set -uo pipefail
export LC_ALL=C
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
NEW=$(git rev-parse 'HEAD~1'); T=$(mktemp -d); ST=internal/graph/store_sqlite
git log --format='  %h %s' --no-walk=unsorted "$NEW" v0.64.14
git worktree add -q --detach $T/old v0.64.14 || { echo "RESULT no copy of v0.64.14: FAIL"; exit 1; }
cat > $ST/zz_count_print_test.go <<'G'
package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func countNodes(repo string, from, to int) (nodes []*graph.Node) {
	for i := from; i < to; i++ {
		file := fmt.Sprintf("%s/d%d/f%d.go", repo, i/400, i/20)
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("%s::F%d", file, i), Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: repo, Language: "go"})
	}
	return nodes
}

func countLinks(nodes []*graph.Node, each int) (edges []*graph.Edge) {
	for i, n := range nodes {
		for k := range each {
			edges = append(edges, &graph.Edge{From: n.ID, To: nodes[(i+k*7+1)%len(nodes)].ID, Kind: graph.EdgeCalls, FilePath: n.FilePath, Line: 10*i + k, Confidence: 1})
		}
	}
	return edges
}

func countPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, b, c int
		var line string
		if err := rows.Scan(&a, &b, &c, &line); err != nil {
			t.Fatal(err)
		}
		out = append(out, line)
	}
	return strings.Join(out, " | ")
}

func countMeasure(t *testing.T, s *Store) {
	s.writeMu.Lock()
	err := s.refreshPlannerStatsLocked(context.Background())
	s.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	recycleStatsReadPool(s.db, s.writerDB)
}

func countShow(t *testing.T, s *Store, name string) {
	const nodesSQL = `SELECT repo_prefix, COUNT(*) FROM nodes WHERE repo_prefix <> '' AND view_gen = ? GROUP BY repo_prefix`
	for _, table := range []string{"nodes", "edges"} {
		rows, err := s.db.Query(`SELECT coalesce(idx, '-') || ' ' || stat FROM sqlite_stat1 WHERE tbl = ? ORDER BY 1`, table)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for rows.Next() {
			var x string
			_ = rows.Scan(&x)
			out = append(out, x)
		}
		rows.Close()
		fmt.Printf("PRINT %s, statistics of %s: %s\n", name, table, strings.Join(out, ", "))
	}
	for _, g := range []int64{0, 7, 8, 9, 10} {
		h := s.AtGeneration(g)
		for _, q := range []struct {
			what, text string
			stmt       *sql.Stmt
		}{{"nodes", nodesSQL, h.stmtAllRepoCountsNodes}, {"links", generationRepoStatsEdgesSQL, h.stmtAllRepoCountsEdges}} {
			if g == 0 && q.what == "links" {
				q.stmt = h.repoEdgeCountsStmt(context.Background())
			}
			var took []float64
			var got map[string]int
			for range 5 {
				start := time.Now()
				m, err := h.scanRepoCounts(context.Background(), q.stmt)
				if err != nil {
					t.Fatal(err)
				}
				got = m
				took = append(took, float64(time.Since(start).Microseconds())/1000)
				if took[0] > 5000 {
					break
				}
			}
			sort.Float64s(took)
			fmt.Printf("PRINT %s, generation %d, %s: %.1f ms (middle of %d), counted %v, plan: %s\n", name, g, q.what, took[len(took)/2], len(took), got, countPlan(t, s.db, q.text, g))
		}
	}
}

func TestPrintCounts(t *testing.T) {
	for _, order := range []string{"measured when large", "measured when small", "never measured", "measured after a bulk load"} {
		t.Run(order, func(t *testing.T) {
			s := openPayloadStore(t)
			stopStoreBackgroundReaders(s)
			small := countNodes("small", 0, 3000)
			large := countNodes("large", 0, 100000)
			if order == "measured after a bulk load" && !s.BeginCoordinatedBulkLoad() {
				t.Fatal("no bulk load")
			}
			add := func(s *Store, nodes []*graph.Node, edges []*graph.Edge) {
				if err := s.AddBatchChecked(nodes, edges); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			add(s, small, countLinks(small, 6))
			if order == "measured when small" {
				countMeasure(t, s)
			}
			for i := 0; i < len(large); i += 10000 {
				add(s, large[i:i+10000], countLinks(large[i:i+10000], 6))
			}
			if order == "measured after a bulk load" {
				if err := s.EndCoordinatedBulkLoad(); err != nil {
					t.Fatal(err)
				}
			}
			for g, n := range map[int64]int{7: 40, 8: 150, 9: 1000} {
				part := small[:n]
				add(s.AtGeneration(g), part, countLinks(part, 10))
			}
			fmt.Printf("PRINT %s: filled in %.0f s\n", order, time.Since(start).Seconds())
			if order == "measured when large" {
				countMeasure(t, s)
			}
			if order == "never measured" {
				if _, err := s.writerDB.Exec(`DELETE FROM sqlite_stat1; ANALYZE sqlite_schema`); err != nil {
					t.Fatal(err)
				}
			}
			recycleStatsReadPool(s.db, s.writerDB)
			countShow(t, s, order)
		})
	}
}
G
cp $ST/zz_count_print_test.go $T/old/$ST/
rc=0
for v in v0.64.14 new; do
  [ $v = new ] && d=. || d=$T/old
  echo "== $(date +%T) $v"
  (cd $d && go test -count=1 -timeout 20m -v ./$ST -run '^TestPrintCounts$') > $T/out.txt 2>&1 || { rc=1; tail -40 $T/out.txt; }
  grep -E '^PRINT|^--- |^ok|^FAIL' $T/out.txt | sed "s/^PRINT/PRINT $v |/" | cut -c1-900
done
echo "RESULT the counts are printed: $([ $rc = 0 ] && echo PASS || echo FAIL)"
exit $rc
