#!/bin/bash
# What a save reads about the other repositories of the store, in three changes: a save that renames something names the files it wrote at
# (HEAD~3), the links at a saved file are read by index under any statistics (HEAD~2), a read that failed is repeated for its own files only
# (HEAD~1). HEAD~4 is the version without them.
# Part 1: format, vet, the callers' index, linter. Part 2: the store, with the plans of the old and the new statement. Part 3: the resolver and
# the saves of the indexer. Each part also shows that the tests fail without the change, and that the change passes without the other two.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
A=$(git rev-parse 'HEAD~3'); B=$(git rev-parse 'HEAD~2'); C=$(git rev-parse 'HEAD~1'); OLD=$(git rev-parse 'HEAD~4'); T=$(mktemp -d); bad=0
git log --format='  %h %s' --no-walk=unsorted "$C" "$B" "$A" "$OLD"
RACE=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
IX=./internal/indexer; RS=./internal/resolver; ST=./internal/graph/store_sqlite; RE=./internal/reach
result() { echo "RESULT $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
around() { grep -E '^ *--- FAIL|^FAIL|panic:' "$1" | head -40; echo "---- the output around the failures"; grep -nE -B25 -A12 '^ *--- FAIL|panic:|\[build failed\]|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:' "$1" | cut -c1-600 | head -300; }
green() { # name, least number of passed tests, arguments
  local n=$1 least=$2 t=$SECONDS; shift 2
  go test -v -count=1 "$@" > $T/out.txt 2>&1; local rc=$? p; p=$(grep -c '^ *--- PASS' $T/out.txt)
  if [ $rc = 0 ] && [ "$p" -ge "$least" ]; then result "$n" "PASS, $p passed, $(grep -c '^ *--- SKIP' $T/out.txt) skipped, $((SECONDS-t)) s"
  else result "$n" "FAIL, code $rc, $p passed, $((SECONDS-t)) s"; around $T/out.txt; fi
}
red() { # name, the tests that must fail (each one), whether others may fail too (yes or no), arguments
  local n=$1 want=$2 more=$3 got w missing=""; shift 3
  go test -v -count=1 "$@" > $T/out.txt 2>&1; got=$(grep -oE '^ *--- FAIL: [^ ]+' $T/out.txt | sed 's/.*: //' | sort | tr '\n' ' ')
  for w in $want; do case " $got" in *" $w "*) ;; *) missing="$missing $w";; esac; done
  if [ -n "$missing" ]; then result "$n" "FAIL, these passed or did not run:$missing"; tail -60 $T/out.txt | cut -c1-600
  elif [ "$more" = no ] && [ "$(echo $got | wc -w)" != "$(echo $want | wc -w)" ]; then result "$n" "FAIL, others failed too"
  else result "$n" "PASS, the tests fail as they should"; fi
  echo "  failed: $got"
  grep -E '^ *(Error|Messages):|_test.go:[0-9]+: ' $T/out.txt | cut -c1-260 | sort | uniq -c | head -24
}
old() { git checkout -q "$OLD" -- "$@"; }
back() { git checkout -q HEAD -- .; }
case $PART in
1)
  step "format"
  out=$(git diff --name-only "$OLD" "$C" -- '*.go' | xargs gofmt -l); [ -z "$out" ] && result format PASS || result format "FAIL, $out"
  step "vet"
  for c in "$A" "$B" "$C"; do
    git checkout -q "$c" -- internal; s=$(git log -1 --format=%h "$c")
    go vet $RE $ST $RS $IX > $T/vet.txt 2>&1 && result "vet of $s" PASS || { result "vet of $s" FAIL; head -60 $T/vet.txt; }
  done; back
  for h in 1 2; do go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" $IX > $T/vet.txt 2>&1 && result "vet of the indexer's tests, half $h alone" PASS || { result "vet of the indexer's tests, half $h alone" FAIL; head -40 $T/vet.txt; }; done
  step "the callers' index"
  green "the whole package of the callers' index, race" 75 "${RACE[@]}" $RE/...
  grep -E '^ *--- PASS: (TestFailedFrontier|TestUnreadFrontier|TestFailedCouplingRead|TestCouplingRetry)' $T/out.txt
  green "the tests of reads twenty times, race" 400 "${RACE[@]}" -count=20 $RE -run 'Frontier|Coupling|Unread'
  old internal/graph internal/resolver internal/indexer
  green "the third change alone, race" 75 "${RACE[@]}" $RE/...
  back; old internal/reach/reach.go internal/reach/topology_status.go
  printf 'package reach\n\nimport "github.com/zzet/gortex/internal/graph"\n\nfunc (c *repoCoupling) known(g graph.Store) bool { return c.ready && c.store == g }\n' > internal/reach/zz_known.go
  red "without the third change" "TestFailedFrontierReadRetiresEveryRecord TestFailedFrontierReadRetiresEveryRecord/past_its_budget TestFailedFrontierReadRetiresEveryRecord/failed TestUnreadFrontierCouplesEveryRepository" no $RE/...
  rm internal/reach/zz_known.go; back
  step "linter"
  export GOMEMLIMIT=9GiB; v=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml); n="golangci-lint-$v-linux-amd64"
  if (cd $T && for f in "$n.tar.gz" "golangci-lint-$v-checksums.txt"; do curl -sSfLO --retry 5 "https://github.com/golangci/golangci-lint/releases/download/v$v/$f" || exit 1; done && grep " $n.tar.gz\$" "golangci-lint-$v-checksums.txt" | sha256sum -c - && tar xzf "$n.tar.gz") &&
     "$T/$n/golangci-lint" run --timeout=30m $RE/... $RS/... $IX/... $ST/... > $T/lint.txt 2>&1; then result "linter $v" PASS; else result "linter $v" FAIL; tail -40 $T/lint.txt; fi ;;
2)
  cat > $ST/zz_coupling_print_test.go <<'G'
package store_sqlite

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// Prints what the read of one saved file costs in a store of two repositories that was measured when it had few nodes and then grew. Forty
// nodes that no repository owns link to the saved file.
func TestPrintCouplingReadOfASavedFile(t *testing.T) {
	const full, per = 40000, 4
	id := func(i int) string { i %= full; return fmt.Sprintf("a/f%d.go::F%d", i/per, i) }
	for _, size := range []int{0, 8, 20, 50, 600} {
		store := couplingStore(t, nil)
		add := func(from, to int) {
			var nodes []*graph.Node
			var edges []*graph.Edge
			for i := from; i < to; i++ {
				file := fmt.Sprintf("a/f%d.go", i/per)
				nodes = append(nodes, &graph.Node{ID: id(i), Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: "a"})
				for line := 1; line <= 3; line++ {
					edges = append(edges, &graph.Edge{From: id(i), To: id(i + line), Kind: graph.EdgeCalls, FilePath: file, Line: line, Confidence: 1})
				}
			}
			store.AddBatch(nodes, edges)
		}
		add(0, size)
		if size > 0 {
			store.writeMu.Lock()
			err := store.refreshPlannerStatsLocked(t.Context())
			store.writeMu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
		for at := size; at < full; at += 5000 {
			add(at, min(at+5000, full))
		}
		nodes := []*graph.Node{couplingNode("b", "G")}
		var edges []*graph.Edge
		for i := range 40 {
			free := fmt.Sprintf("dep::m/n%d::X", i)
			nodes = append(nodes, &graph.Node{ID: free, Kind: graph.KindFunction, Name: "X"})
			edges = append(edges, couplingLink(free, id(i%per)), couplingLink("b/f.go::G", free))
		}
		store.AddBatch(nodes, edges)
		recycleStatsReadPool(store.db, store.writerDB)
		var took []float64
		var pairs [][2]string
		for range 3 {
			start := time.Now()
			var err error
			if pairs, err = store.RepoCouplingPairsForFiles(t.Context(), []string{"a/f0.go"}); err != nil {
				t.Fatal(err)
			}
			took = append(took, float64(time.Since(start).Microseconds())/1000)
		}
		slices.Sort(took)
		slices.SortFunc(pairs, func(a, b [2]string) int { return strings.Compare(a[0]+" "+a[1], b[0]+" "+b[1]) })
		var stats []string
		if rows, err := store.db.Query(`SELECT idx || '=' || stat FROM sqlite_stat1 WHERE tbl = 'edges' AND idx IS NOT NULL ORDER BY idx`); err == nil {
			for rows.Next() {
				var s string
				_ = rows.Scan(&s)
				stats = append(stats, s)
			}
			_ = rows.Close()
		}
		fmt.Printf("PRINT measured with %d nodes, 120,000 links now: one file read in %.1f ms (middle of 3), pairs %v\n", size, took[1], pairs)
		fmt.Printf("PRINT   statistics of the links: %s\n", strings.Join(stats, "; "))
		files := `["a/f0.go"]`
		for _, line := range explainQueryPlanArgs(t, store, repoCouplingPairsForFilesSQL, files, files, files, 0, 0, 0) {
			if strings.Contains(line, " e ") || strings.HasPrefix(line, "SCAN") || strings.Contains(line, " o ") || strings.Contains(line, " i ") {
				fmt.Printf("PRINT     %s\n", line)
			}
		}
		for _, line := range explainQueryPlanArgs(t, store, repoCouplingPairsSQL, 0, 0, 1) {
			if strings.Contains(line, " o ") {
				fmt.Printf("PRINT   whole store: %s\n", line)
			}
		}
	}
}
G
  step "the plans, new statement"
  go test -count=1 $ST -run '^TestPrintCouplingReadOfASavedFile$' -v 2>&1 | grep -E 'PRINT|FAIL|panic|zz_|^ok' | tee $T/new.txt
  step "the store"
  green "the reads of the store and their plans, race" 20 "${RACE[@]}" $ST -run 'RepoCoupling|PerSaveFrontier|RepoPrefix'
  grep -E '^ *--- PASS: Test(RepoCoupling|PerSave)' $T/out.txt | head -60
  old internal/graph/store_sqlite/reach_coupling.go
  step "the plans, old statement"
  go test -count=1 $ST -run '^TestPrintCouplingReadOfASavedFile$' -v 2>&1 | grep -E 'PRINT|FAIL|panic|zz_|^ok' | tee $T/old.txt
  # The same answer from both, whatever the statistics.
  same=yes; diff <(grep -o 'pairs .*' $T/new.txt) <(grep -o 'pairs .*' $T/old.txt) || same=no; [ "$(grep -c 'pairs ' $T/new.txt)" = 5 ] || same="no, $(grep -c 'pairs ' $T/new.txt) of 5 stores"
  [ "$same" = yes ] && result "both statements find the same pairs" PASS || result "both statements find the same pairs" "FAIL, $same"
  slow=$(grep -oE 'one file read in [0-9.]+' $T/new.txt | awk '$5 > 100 {n++} END {print n+0}'); [ "$slow" = 0 ] && result "the new statement reads one file in at most 100 ms" PASS || result "the new statement reads one file in at most 100 ms" "FAIL, $slow of 5 slower"
  red "without the second change" "TestRepoCouplingPlansHoldForAnyStatistics TestRepoCouplingPlansHoldForAnyStatistics/measured_with_0_nodes TestRepoCouplingReadsReportEveryPair TestRepoCouplingReadsReportEveryPair/a_store_with_one_repository" yes $ST -run 'RepoCoupling|PerSaveFrontier'
  back; rm -f $ST/zz_coupling_print_test.go ;;
3)
  step "the resolver"
  green "the whole resolver, race" 500 -timeout 40m "${RACE[@]}" $RS/...
  grep -E '^ *--- PASS: TestBoundByName' $T/out.txt
  step "the saves"
  N='^(TestMultiIndexer_VanishedNamesKeepCrossRepoPassScoped|TestRenamingSaveKeepsTheRepositoryCoupling)$'
  M='VanishedNames|RenamingSave|Catchup|CatchUp|Interleave|Coupling|Topology|WriteRefused|Refus|Rename|IncrementalReindexRepo'
  green "the new tests, race" 7 "${RACE[@]}" $IX -run "$N"
  grep -E '^ *--- PASS' $T/out.txt
  green "the new test of a renaming save twenty times, race" 60 "${RACE[@]}" -count=20 $IX -run '^TestRenamingSaveKeepsTheRepositoryCoupling$'
  green "the related tests of the indexer, race" 80 -timeout 40m "${RACE[@]}" $IX -run "$M"
  old internal/graph internal/reach
  green "the first change alone, race" 7 "${RACE[@]}" $IX -run "$N"
  back; old internal/indexer/incremental_watcher_batch.go
  red "without the first change" "TestMultiIndexer_VanishedNamesKeepCrossRepoPassScoped TestMultiIndexer_VanishedNamesKeepCrossRepoPassScoped/vanished_names_only TestRenamingSaveKeepsTheRepositoryCoupling TestRenamingSaveKeepsTheRepositoryCoupling/split=false TestRenamingSaveKeepsTheRepositoryCoupling/split=true" no $IX -run "$N"
  back ;;
esac
step "end, code $bad"; exit $bad
