#!/bin/bash
# After a worktree's layer is built, its edges are counted without reading every node of the store. The tests on Windows, for the commit below this branch's own one.
# Part 1: the new tests, the whole store package. Parts 2 and 3: the whole indexer package, one half each.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
go version; echo "$(nproc) processors"; git log --format='  %h %s' -2 'HEAD^'
T=$(mktemp -d); ST=./internal/graph/store_sqlite; bad=0
result() { echo "RESULT Windows, $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
green() { # name, least number of passed tests, arguments
  local n=$1 least=$2 t=$SECONDS; shift 2
  go test -v -count=1 "$@" > $T/out.txt 2>&1; local rc=$? p; p=$(grep -c '^ *--- PASS' $T/out.txt)
  if [ $rc = 0 ] && [ "$p" -ge "$least" ]; then result "$n" "PASS, $p passed, $(grep -c '^ *--- SKIP' $T/out.txt) skipped, $((SECONDS-t)) s"
  else result "$n" "FAIL, code $rc, $p passed, $((SECONDS-t)) s"; grep -E '^ *--- FAIL|^FAIL|panic:' $T/out.txt | head -40; grep -nE -B25 -A12 '^ *--- FAIL|panic:|\[build failed\]|^[^ ]+\.go:[0-9]+:[0-9]+:' $T/out.txt | cut -c1-600 | head -300; fi
}
complete() { # group of the runner of a pull request
  local t=$SECONDS; step "$1"
  TEST_WINDOWS=true TEST_RACE=false GORTEX_TEST_DEEP=0 go run ./scripts/ci-test --partition "$1" > $T/out.txt 2>&1; local rc=$?
  if [ $rc = 0 ]; then result "complete package, $1" "PASS, the runner says: $(grep -oE 'runs [0-9]+ tests' $T/out.txt | head -4 | paste -sd, -), $((SECONDS-t)) s"
  else tail -3 $T/out.txt | cut -c1-300; result "complete package, $1" "FAIL, code $rc: $(grep -oE -- '--- FAIL: [^ ]+' $T/out.txt | sort -u | cut -c11- | tr '\n' ' ')"
    grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' $T/out.txt | grep -B 40 -A 6 -E -- '--- FAIL|panic:' | cut -c1-600 | tail -n 400; fi
}
case $PART in
1)
  green "the new tests and those of the same counts" 20 $ST -run '^(TestEdgeCountOfALayerReadsNoOtherNodes|TestRepoCountsOfALayerMatchTheirDefinition|TestRepoStatsExactEdgeCounts|TestScan.*)$'
  complete store ;;
2) complete indexer:1/2 ;;
3) complete indexer:2/2 ;;
esac
step "end, code $bad"; exit $bad
