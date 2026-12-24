#!/bin/bash
# Two changes to what a save reads about the links between repositories, merged with the store that keeps its links by symbol number (HEAD~1).
# Part 1: everything compiles, the callers' index, the store's reads and their plans. Part 2: the resolver, linter. Part 3: the saves of the indexer.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
NEW=$(git rev-parse 'HEAD~1'); FIRST=$(git rev-parse "$NEW^1"); SECOND=$(git rev-parse "$NEW^2"); BASE=$(git rev-parse "$FIRST^1"); T=$(mktemp -d); bad=0
echo "commit under test: $NEW"; git log --format='  %h %s' --no-walk=unsorted "$NEW" "$FIRST" "$SECOND" "$BASE"
RACE=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
IX=./internal/indexer; RE=./internal/reach; ST=./internal/graph/store_sqlite; RS=./internal/resolver
result() { echo "RESULT $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
around() { grep -E '^ *--- FAIL|^FAIL|panic:' "$1" | head -40; echo "---- the output around the failures"; grep -nE -B25 -A12 '^ *--- FAIL|panic:|\[build failed\]|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:' "$1" | cut -c1-600 | head -300; }
green() { # name, least number of passed tests, arguments
  local n=$1 least=$2 t=$SECONDS; shift 2
  go test -v -count=1 "$@" > $T/out.txt 2>&1; local rc=$? p; p=$(grep -c '^ *--- PASS' $T/out.txt)
  if [ $rc = 0 ] && [ "$p" -ge "$least" ]; then result "$n" "PASS, $p passed, $(grep -c '^ *--- SKIP' $T/out.txt) skipped, $((SECONDS-t)) s"
  else result "$n" "FAIL, code $rc, $p passed, $((SECONDS-t)) s"; around $T/out.txt; fi
}
red() { # name, the tests that must fail (exactly these), a text that must be in the output, arguments
  local n=$1 want=$2 text=$3 got w missing=""; shift 3
  go test -v -count=1 "$@" > $T/out.txt 2>&1; got=$(grep -oE '^ *--- FAIL: [^ ]+' $T/out.txt | sed 's/.*: //' | sort | tr '\n' ' ')
  for w in $want; do case " $got" in *" $w "*) ;; *) missing="$missing $w";; esac; done
  if [ -n "$missing" ]; then result "$n" "FAIL, these passed or did not run:$missing"; tail -60 $T/out.txt | cut -c1-600
  elif [ "$(echo $got | wc -w)" != "$(echo $want | wc -w)" ]; then result "$n" "FAIL, others failed too"
  elif ! grep -qF "$text" $T/out.txt; then result "$n" "FAIL, they fail for another reason"; tail -60 $T/out.txt | cut -c1-600
  else result "$n" "PASS, the tests fail as they should"; fi
  echo "  failed: $got"
  grep -E '^ *(Error|Messages|expected|actual) *:|_test.go:[0-9]+: ' $T/out.txt | cut -c1-260 | sort | uniq -c | head -24
}
back() { git checkout -q HEAD -- .; }
case $PART in
1)
  step "format"
  out=$(git diff --name-only "$BASE" "$NEW" -- '*.go' | xargs gofmt -l); [ -z "$out" ] && result format PASS || result format "FAIL, $out"
  step "everything compiles, tests too"
  go vet ./internal/... ./cmd/... > $T/vet.txt 2>&1 && result "vet of all packages" PASS || { result "vet of all packages" FAIL; grep -v '^# ' $T/vet.txt | head -60; }
  for h in 1 2; do go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" $IX > $T/vet.txt 2>&1 && result "vet of the indexer's tests, half $h alone" PASS || { result "vet of the indexer's tests, half $h alone" FAIL; head -40 $T/vet.txt; }; done
  step "the callers' index"
  NAME=TestFrontierIsReadOnlyWhileTheCouplingCanGrow
  green "the whole package of the callers' index, race" 100 "${RACE[@]}" $RE/...
  green "the newest test of it twenty times, race" 60 "${RACE[@]}" -count=20 $RE -run "^$NAME\$"
  step "the store's reads and their plans"
  green "the store's reads of links between repositories, race" 18 "${RACE[@]}" $ST -run 'RepoCoupling'
  grep -E '^--- PASS' $T/out.txt
  green "the plans of the statements of a save, race" 20 "${RACE[@]}" $ST -run 'SaveFindsItsEdges|SaveGivesTheSame|MeasuredStatistics|PlanLock|PlansHold|FrontierPlan|WithoutTheEdgeIndexes'
  git checkout -q "$FIRST" -- $ST/reach_coupling.go
  red "without the list of repositories, the store" "TestRepoCouplingOfTheOnlyRepositoryIsAssumed TestRepoCouplingPairsAreTheSameForEveryPageSize TestRepoCouplingPairsMatchTheirDefinition" "pairs of a store with one repository" $ST -run RepoCoupling
  red "without the list of repositories, the callers' index" "$NAME $NAME/a_repository_that_nothing_joins" "kept the record of c/c.go::C" $RE -run "^$NAME\$"
  back
  step "the plans at 36 sizes, with the statistics that the program writes"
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

func measuredStore(t *testing.T, nodes []*graph.Node, edges []*graph.Edge) *Store {
	t.Helper()
	store := couplingStore(t, nodes, edges...)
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
		if len(word) < 2 || !slices.Contains([]string{"n", "e", "nf", "nt", "o", "i", "ni", "s", "sf", "st", "si", "nodes", "edges", "symbol_ids", "edge_paths"}, word[1]) {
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
	bad, plans := 0, 0
	for _, shape := range []struct {
		name  string
		build func(int) ([]*graph.Node, []*graph.Edge)
	}{{"calls only", callsOnly}, {"project", project}} {
		seen := map[string][]int{}
		for _, size := range sizes {
			nodes, edges := shape.build(size)
			store := measuredStore(t, nodes, edges)
			if size == 13 {
				fmt.Printf("PRINT statistics of 13 links, %s: %s\n", shape.name, statistics(t, store, "edges"))
			}
			for name, plan := range map[string][]string{
				"links at files":            explainQueryPlanArgs(t, store, repoCouplingPairsForFilesSQL, files, 0, files, files, 0, 0, 0),
				"links without named index": explainQueryPlanArgs(t, store, edgeIndexHint.ReplaceAllString(strings.ReplaceAll(repoCouplingPairsForFilesSQL, " NOT INDEXED", ""), ""), files, 0, files, files, 0, 0, 0),
				"repositories":              explainQueryPlanArgs(t, store, repoCouplingReposSQL, 0),
				"symbols":                   explainQueryPlanArgs(t, store, symbolReposSQL, 0, "", 10),
				"links by symbol":           explainQueryPlanArgs(t, store, joinedSymbolsSQL, 0, 0, 0, 10),
			} {
				if size == 13 && shape.name == "project" {
					fmt.Printf("PRINT plan of %s with 13 links: %s\n", name, strings.Join(plan, " | "))
				}
				found := walks(plan)
				key := name + ": no walk"
				if len(found) > 0 {
					key = name + ": WALKS " + strings.Join(found, " | ")
				}
				if name != "links without named index" {
					bad += len(found)
					plans++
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
			fmt.Printf("PRINT plan, %s, %s, at sizes %v\n", shape.name, key, seen[key])
		}
	}
	fmt.Printf("PRINT plans: %d, walks in them: %d\n", plans, bad)
}

// The reads after the store has grown to 120,000 links: one saved file that forty nodes without a repository link to, and the whole store.
func TestPrintCouplingTimeAfterGrowth(t *testing.T) {
	for _, size := range []int{13, 25, 100, 700, 5000} {
		nodes, edges := project(size)
		store := measuredStore(t, nodes, edges)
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
		middle := func(read func() ([][2]string, error)) float64 {
			var took []float64
			for range 3 {
				start := time.Now()
				if _, err := read(); err != nil {
					t.Fatal(err)
				}
				took = append(took, float64(time.Since(start).Microseconds())/1000)
			}
			slices.Sort(took)
			return took[1]
		}
		one := middle(func() ([][2]string, error) {
			return store.RepoCouplingPairsForFiles(t.Context(), []string{"a/big0.go"})
		})
		all := middle(func() ([][2]string, error) { return store.RepoCouplingPairs(t.Context()) })
		fmt.Printf("PRINT time, measured with %d links, 120,000 links now: one file %.1f ms, whole store %.1f ms (middle of 3)\n", size, one, all)
		_ = store.Close()
	}
}
G
  gofmt -l $ST/zz_plans_print_test.go
  go test -count=1 -timeout 30m $ST -run '^TestPrintCoupling(Plans|TimeAfterGrowth)$' -v > $T/plans.txt 2>&1 || { result "the plans" "FAIL, the test ended with an error"; tail -30 $T/plans.txt; }
  grep PRINT $T/plans.txt | sed 's/^PRINT //'
  n=$(sed -n 's/^PRINT plans: \([0-9]*\), walks in them: \([0-9]*\)$/\2 of \1/p' $T/plans.txt)
  case "$n" in "0 of "*) result "no read walks through all links, at 36 sizes and 2 shapes ($n plans)" PASS;; *) result "no read walks through all links" "FAIL, ${n:-no number} plans";; esac
  echo "RESULT one file, then the whole store, measured with 13, 25, 100, 700, 5,000 links, ms: $(sed -n 's/^PRINT time.*one file \([0-9.]*\) ms, whole store \([0-9.]*\) ms.*/\1\/\2/p' $T/plans.txt | tr '\n' ' ')"
  rm $ST/zz_plans_print_test.go ;;
2)
  step "the resolver"
  green "the whole resolver, race" 3000 -timeout 40m "${RACE[@]}" $RS/...
  LIST=TestBoundFilesListsTheFileOfEveryBoundReference
  sed -i "s/own || graph.IsUnresolvedTarget(edge.To)/own \&\& len(stats.ownFiles) == 0 || graph.IsUnresolvedTarget(edge.To)/" $RS/resolver.go; git diff --shortstat
  red "when references to the saved file are listed too" "$LIST $LIST/over_the_file" "files of the bound references" $RS -run "^$LIST\$"
  back
  sed -i "s/^\t\t\t\tstats.noteBound(edge)\$/\t\t\t\tif stats.ownFiles == nil { stats.noteBound(edge) }/" $RS/resolver.go; git diff --shortstat
  red "when only the pass over names lists files" "$LIST $LIST/over_the_file TestBoundFilesSaysWhenItMissesAFile TestBoundFilesSaysWhenItMissesAFile/a_bound_reference_has_no_file/over_the_file" "files of the bound references" $RS -run "^TestBoundFiles"
  back
  step "linter"
  export GOMEMLIMIT=9GiB; v=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml); n="golangci-lint-$v-linux-amd64"
  if (cd $T && for f in "$n.tar.gz" "golangci-lint-$v-checksums.txt"; do curl -sSfLO --retry 5 "https://github.com/golangci/golangci-lint/releases/download/v$v/$f" || exit 1; done && grep " $n.tar.gz\$" "golangci-lint-$v-checksums.txt" | sha256sum -c - && tar xzf "$n.tar.gz") &&
     "$T/$n/golangci-lint" run --timeout=30m $RE/... $ST/... $RS/... $IX/... > $T/lint.txt 2>&1; then result "linter $v" PASS; else result "linter $v" FAIL; tail -40 $T/lint.txt; fi ;;
3)
  step "the saves"
  green "the two new tests of a renaming save ten times, race" 20 "${RACE[@]}" -count=10 $IX -run '^(TestRenamingSaveKeepsTheRepositoryCoupling|TestRenamingSaveShowsTheCallerItBoundInAnotherRepository)$'
  green "the list that a save hands on, race" 6 "${RACE[@]}" $IX -run '^TestMultiIndexer_VanishedNamesKeepCrossRepoPassScoped$'
  VN=TestMultiIndexer_VanishedNamesKeepCrossRepoPassScoped
  sed -i "0,/^\t\t\tnoteBound(stats)\$/s///" $IX/incremental_watcher_batch.go; git diff --shortstat
  red "when the save leaves out the list of the pass over its files" "TestRenamingSaveShowsTheCallerItBoundInAnotherRepository $VN $VN/bound_by_the_pass_over_the_file" "the impact answer misses the caller that the save bound" $IX -run "^($VN|TestRenamingSaveShowsTheCallerItBoundInAnotherRepository)\$"
  back
  green "the related tests of the indexer, race" 600 -timeout 40m "${RACE[@]}" $IX -run 'VanishedNames|RenamingSave|Catchup|CatchUp|Interleave|Coupling|Topology|Impact|WriteRefused|Refus|Rename|IncrementalReindexRepo' ;;
esac
step "end, code $bad"; exit $bad
