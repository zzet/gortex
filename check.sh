#!/bin/bash
# Which plan do the reads of the links between repositories get, when the statistics were written by the program while the store was small?
# HEAD~1 is the version under test; the statement before the change is the one of HEAD~5. Two shapes of a small project, 36 sizes, with and without the
# two indexes that the program builds later. Then the time of one read, after each of five small stores has grown to 120,000 links.
set -uo pipefail
export LC_ALL=C
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
NEW=$(git rev-parse 'HEAD~1'); OLD=$(git rev-parse 'HEAD~5'); T=$(mktemp -d); bad=0
git log --format='  %h %s' --no-walk=unsorted "$NEW" "$OLD"
ST=./internal/graph/store_sqlite
result() { echo "RESULT $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
cat > $ST/zz_plans_print_test.go <<'G'
package store_sqlite

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// callsOnly gives each function three calls; project gives each file a type and functions that the file defines, that call each other, use the type and
// call something that no repository owns.
func callsOnly(links int) (nodes []*graph.Node, edges []*graph.Edge) {
	size := max((links+2)/3, 1)
	id := func(i int) string { i %= size; return fmt.Sprintf("a/f%d.go::F%d", i/4, i) }
	for i := range size {
		file := fmt.Sprintf("a/f%d.go", i/4)
		nodes = append(nodes, &graph.Node{ID: id(i), Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: "a"})
		for line := 1; line <= 3 && len(edges) < links; line++ {
			edges = append(edges, &graph.Edge{From: id(i), To: id(i + line), Kind: graph.EdgeCalls, FilePath: file, Line: line, Confidence: 1})
		}
	}
	return nodes, edges
}

func project(links int) (nodes []*graph.Node, edges []*graph.Edge) {
	for f := 0; len(edges) < links; f++ {
		file := fmt.Sprintf("a/f%d.go", f)
		free := fmt.Sprintf("dep::m::X%d", f%5)
		link := func(from, to string, kind graph.EdgeKind, line int) {
			if len(edges) < links {
				edges = append(edges, &graph.Edge{From: from, To: to, Kind: kind, FilePath: file, Line: line, Confidence: 1})
			}
		}
		nodes = append(nodes, &graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file, RepoPrefix: "a"},
			&graph.Node{ID: file + "::T", Kind: graph.KindType, Name: "T", FilePath: file, RepoPrefix: "a"})
		if f < 5 {
			nodes = append(nodes, &graph.Node{ID: free, Kind: graph.KindFunction, Name: "X"})
		}
		link(file, file+"::T", graph.EdgeDefines, 1)
		link(file, free, graph.EdgeImports, 1)
		for i := range 3 {
			fn := fmt.Sprintf("%s::F%d", file, i)
			nodes = append(nodes, &graph.Node{ID: fn, Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: "a"})
			link(file, fn, graph.EdgeDefines, 10*i)
			link(fn, fmt.Sprintf("%s::F%d", file, (i+1)%3), graph.EdgeCalls, 10*i+1)
			link(fn, file+"::T", graph.EdgeReferences, 10*i+2)
			link(fn, free, graph.EdgeCalls, 10*i+3)
		}
		link(free, file+"::T", graph.EdgeReferences, 40)
	}
	return nodes, edges
}

func measuredStore(t *testing.T, nodes []*graph.Node, edges []*graph.Edge, later bool) *Store {
	t.Helper()
	store := couplingStore(t, nodes, edges...)
	if later {
		for _, ddl := range []string{edgesByKindGenerationIndexDDL, edgesByFileGenerationIndexDDL} {
			if _, err := store.writerDB.Exec(ddl); err != nil {
				t.Fatal(err)
			}
		}
	}
	store.writeMu.Lock()
	err := store.refreshPlannerStatsLocked(t.Context())
	store.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	recycleStatsReadPool(store.db, store.writerDB)
	return store
}

func statistics(t *testing.T, store *Store, table string) string {
	t.Helper()
	rows, err := store.db.Query(`SELECT idx || ' ' || stat FROM sqlite_stat1 WHERE tbl = ? AND idx IS NOT NULL ORDER BY idx`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

// walks returns the lines of a plan that read a whole table, or all of a generation, for each row before them.
func walks(plan []string) (out []string) {
	for _, line := range plan {
		line = trimPlanLine(line)
		word := strings.Fields(line)
		if len(word) < 2 || !slices.Contains([]string{"n", "e", "nf", "nt", "o", "i", "ni"}, word[1]) {
			continue
		}
		if word[0] == "SCAN" || strings.HasSuffix(line, "(view_gen=?)") {
			out = append(out, line)
		}
	}
	return out
}

func TestPrintCouplingPlans(t *testing.T) {
	sizes := []int{1, 2, 3, 5, 8, 10, 13, 16, 20, 25, 30, 40, 50, 64, 80, 100, 130, 160, 200, 250, 320, 400, 500, 600, 700, 800, 1000, 1300, 1600, 2000, 2500, 3200, 4000, 5000, 7000, 10000}
	files := `["a/f0.go"]`
	bad := 0
	for _, later := range []bool{false, true} {
		for _, shape := range []struct {
			name  string
			build func(int) ([]*graph.Node, []*graph.Edge)
		}{{"calls only", callsOnly}, {"project", project}} {
			seen := map[string][]int{}
			for _, size := range sizes {
				nodes, edges := shape.build(size)
				store := measuredStore(t, nodes, edges, later)
				if size == 13 {
					fmt.Printf("PRINT statistics of 13 links, %s, later indexes %t: %s\n", shape.name, later, statistics(t, store, "edges"))
				}
				for name, plan := range map[string][]string{
					"files":       explainQueryPlanArgs(t, store, repoCouplingPairsForFilesSQL, files, files, files, 0, 0, 0),
					"whole store": explainQueryPlanArgs(t, store, repoCouplingPairsSQL, 0, 0, 1),
				} {
					found := walks(plan)
					bad += len(found)
					key := name + ": no walk"
					if len(found) > 0 {
						key = name + ": WALKS " + strings.Join(found, " | ")
					}
					seen[key] = append(seen[key], size)
				}
				_ = store.Close()
			}
			var keys []string
			for key := range seen {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				fmt.Printf("PRINT plan, %s, later indexes %t, %s, at sizes %v\n", shape.name, later, key, seen[key])
			}
		}
	}
	fmt.Printf("PRINT walks in all: %d\n", bad)
}

// One read of a saved file that forty nodes without a repository link to, after the store has grown.
func TestPrintCouplingTimeAfterGrowth(t *testing.T) {
	for _, later := range []bool{false, true} {
		for _, size := range []int{13, 25, 100, 700, 5000} {
			nodes, edges := project(size)
			store := measuredStore(t, nodes, edges, later)
			const full, per = 40000, 4
			id := func(i int) string { i %= full; return fmt.Sprintf("a/big%d.go::F%d", i/per, i) }
			for at := 0; at < full; at += 5000 {
				var nodes []*graph.Node
				var edges []*graph.Edge
				for i := at; i < at+5000; i++ {
					file := fmt.Sprintf("a/big%d.go", i/per)
					nodes = append(nodes, &graph.Node{ID: id(i), Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: "a"})
					for line := 1; line <= 3; line++ {
						edges = append(edges, &graph.Edge{From: id(i), To: id(i + line), Kind: graph.EdgeCalls, FilePath: file, Line: line, Confidence: 1})
					}
				}
				store.AddBatch(nodes, edges)
			}
			free := []*graph.Node{couplingNode("b", "G")}
			var links []*graph.Edge
			for i := range 40 {
				name := fmt.Sprintf("dep::m/n%d::X", i)
				free = append(free, &graph.Node{ID: name, Kind: graph.KindFunction, Name: "X"})
				links = append(links, couplingLink(name, id(i%per)), couplingLink("b/f.go::G", name))
			}
			store.AddBatch(free, links)
			recycleStatsReadPool(store.db, store.writerDB)
			var took []float64
			for range 3 {
				start := time.Now()
				if _, err := store.RepoCouplingPairsForFiles(t.Context(), []string{"a/big0.go"}); err != nil {
					t.Fatal(err)
				}
				took = append(took, float64(time.Since(start).Microseconds())/1000)
			}
			slices.Sort(took)
			fmt.Printf("PRINT time, measured with %d links, later indexes %t, 120,000 links now: one file read in %.1f ms (middle of 3)\n", size, later, took[1])
			_ = store.Close()
		}
	}
}
G
gofmt -l $ST/zz_plans_print_test.go; go vet $ST || { result "the test compiles" FAIL; exit 1; }
for v in new old; do
  [ $v = old ] && git checkout -q "$OLD" -- $ST/reach_coupling.go
  echo "== $(date '+%T') the plans, $v statement"
  go test -count=1 -timeout 30m $ST -run '^TestPrintCoupling(Plans|TimeAfterGrowth)$' -v > $T/$v.txt 2>&1 || { result "$v statement" "FAIL, the test ended with an error"; tail -30 $T/$v.txt; }
  grep PRINT $T/$v.txt | sed "s/^PRINT/$v:/"
done
n=$(sed -n 's/^PRINT walks in all: //p' $T/new.txt); o=$(sed -n 's/^PRINT walks in all: //p' $T/old.txt)
[ "$n" = 0 ] && result "the new statement never walks through all links, at 36 sizes, 2 shapes, with and without the later indexes" PASS || result "the new statement never walks" "FAIL, ${n:-no number} walks"
echo "RESULT the old statement: ${o:-no number} walks in the same 288 plans"
for v in old new; do echo "RESULT time of one read, $v statement, measured with 13, 25, 100, 700, 5,000 links (without, then with the later indexes), ms: $(sed -n 's/^PRINT time.*read in \([0-9.]*\) ms.*/\1/p' $T/$v.txt | tr '\n' ' ')"; done
echo "== $(date '+%T') end, code $bad"; exit $bad
