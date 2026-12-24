#!/bin/bash
# A save that tries the files of an earlier refused write again lists them also when the pass across repositories is refused (HEAD~1).
# The indexer compiles in both halves, the test of the list passes, one row of it fails without the change, the saves of the indexer pass.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
NEW=$(git rev-parse 'HEAD~1'); FIRST=$(git rev-parse "$NEW^1"); SECOND=$(git rev-parse "$NEW^2"); T=$(mktemp -d); bad=0
echo "commit under test: $NEW"; git log --format='  %h %s' --no-walk=unsorted "$NEW" "$FIRST" "$SECOND"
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
VN=TestMultiIndexer_VanishedNamesKeepCrossRepoPassScoped
step "format, everything compiles"
out=$(git diff --name-only "$FIRST" "$NEW" -- '*.go' | xargs gofmt -l); [ -z "$out" ] && result format PASS || result format "FAIL, $out"
go vet $IX > $T/vet.txt 2>&1 && result "vet of the indexer" PASS || { result "vet of the indexer" FAIL; head -40 $T/vet.txt; }
for h in 1 2; do go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" $IX > $T/vet.txt 2>&1 && result "vet of the indexer's tests, half $h alone" PASS || { result "vet of the indexer's tests, half $h alone" FAIL; head -40 $T/vet.txt; }; done
step "the list that a save hands on"
green "the list that a save hands on, five times, race" 35 "${RACE[@]}" -count=5 $IX -run "^$VN\$"
git checkout -q "$FIRST" -- $IX/incremental_watcher_batch.go; git diff --cached --shortstat
red "without the change" "$VN $VN/refused_write_across_repositories_in_the_retry_of_another_file" "the files of the save and of what its passes bound" $IX -run "^$VN\$"
back
step "the saves"
green "the related tests of the indexer, race" 600 -timeout 40m "${RACE[@]}" $IX -run 'VanishedNames|RenamingSave|Catchup|CatchUp|Interleave|Coupling|Topology|Impact|WriteRefused|Refus|Rename|Retry|IncrementalReindexRepo|IncrementalWatcherPaths'
step "end, code $bad"; exit $bad
