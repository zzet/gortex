#!/bin/bash
# After a layer is built, its links are counted per repository. Four forms of that statement in HEAD~1, and the one of v0.64.14: which plans do they get, do they
# count the same, and how long do they take, in small layers and in the main copy (generation 0) of a store whose nodes have wide rows? With statistics of the
# grown store, of the store while it was small, after a bulk load, and with none.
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
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("%s::F%d", file, i), Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: repo, Language: "go", Meta: map[string]any{"signature": fmt.Sprintf("func F%d(ctx context.Context, name string) (int, error)", i), "doc": strings.Repeat(fmt.Sprintf("F%d does something, and this says what. ", i), 14)}})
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
	for _, g := range []int64{0, 7, 8, 9} {
		h := s.AtGeneration(g)
		forms := []struct{ what, text string }{{"join", generationRepoStatsEdgesSQL}}
		if strings.Contains(generationRepoStatsEdgesSQL, "symbol_ids") {
			byKey := "nodes n INDEXED BY " + nodesPrimaryKeyIndexName
			forms = append(forms,
				struct{ what, text string }{"subquery per link", `SELECT COALESCE((SELECT n.repo_prefix FROM ` + byKey + `
		WHERE n.view_gen = e.view_gen AND n.id = (SELECT text FROM symbol_ids WHERE key = e.from_key)), ''), COUNT(*)
	FROM edges e INDEXED BY edges_by_from_to WHERE e.view_gen = ? GROUP BY 1`},
				struct{ what, text string }{"subquery per source", `SELECT COALESCE((SELECT n.repo_prefix FROM ` + byKey + `
		WHERE n.view_gen = ?1 AND n.id = (SELECT text FROM symbol_ids WHERE key = e.from_key)), ''), SUM(e.links)
	FROM (SELECT from_key, COUNT(*) AS links FROM edges INDEXED BY edges_by_from_to WHERE view_gen = ?1 GROUP BY from_key) e GROUP BY 1`},
				struct{ what, text string }{"join, both by the parameter", `SELECT n.repo_prefix, COUNT(*)
	FROM edges e INDEXED BY edges_by_from_to CROSS JOIN ` + byKey + ` ON n.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND n.view_gen = ?1
	WHERE e.view_gen = ?1 GROUP BY n.repo_prefix`})
		}
		first := ""
		for _, q := range forms {
			stmt, err := s.db.Prepare(q.text)
			if err != nil {
				t.Fatal(err)
			}
			var took []float64
			var got map[string]int
			for range 5 {
				start := time.Now()
				m, err := h.scanRepoCounts(context.Background(), stmt)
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
			if first == "" {
				first = fmt.Sprint(got)
			} else if first != fmt.Sprint(got) {
				t.Errorf("%s, generation %d, %s counted %v, the first form %s", name, g, q.what, got, first)
			}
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
				if _, err := s.writerDB.Exec(`DELETE FROM sqlite_stat1; ANALYZE sqlite_schema`); err != nil && !strings.Contains(err.Error(), "no such table") {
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
  grep -E '^PRINT|^--- |^ok|^FAIL' $T/out.txt | sed "s/^PRINT/PRINT $v |/" | cut -c1-900 | tee -a $T/all.txt
done
result() { echo "RESULT $1"; }
grep -hE '^PRINT' $T/all.txt | grep ', generation ' | awk -F'|' '{print}' > $T/lines.txt
for f in "join" "subquery per link" "subquery per source" "join, both by the parameter"; do
  result "$f: $(grep -F "PRINT new" $T/lines.txt | grep -F ", $f: " | grep -c 'BLOOM FILTER') of $(grep -F "PRINT new" $T/lines.txt | grep -cF ", $f: ") plans have the filter"
done
echo "RESULT every form counts the same and all is printed: $([ $rc = 0 ] && echo PASS || echo FAIL)"
exit $rc
