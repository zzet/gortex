#!/bin/bash
# The fourth change to what a save reads about the other repositories of the store (HEAD~1; HEAD~2 is the version without it): a save that bound an
# edge inside another repository retires every stored impact answer.
# Part 1: format, vet, the callers' index, linter. Part 2: the saves of the indexer. Each part also shows that the new tests fail without the change.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
NEW=$(git rev-parse 'HEAD~1'); OLD=$(git rev-parse 'HEAD~2'); T=$(mktemp -d); bad=0
git log --format='  %h %s' --no-walk=unsorted "$NEW" "$OLD"
RACE=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
IX=./internal/indexer; RE=./internal/reach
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
old() { git checkout -q "$OLD" -- "$@"; }
back() { git checkout -q HEAD -- .; }
case $PART in
1)
  step "format"
  out=$(git diff --name-only "$OLD" "$NEW" -- '*.go' | xargs gofmt -l); [ -z "$out" ] && result format PASS || result format "FAIL, $out"
  step "vet"
  go vet $RE $IX > $T/vet.txt 2>&1 && result vet PASS || { result vet FAIL; head -60 $T/vet.txt; }
  for h in 1 2; do go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" $IX > $T/vet.txt 2>&1 && result "vet of the indexer's tests, half $h alone" PASS || { result "vet of the indexer's tests, half $h alone" FAIL; head -40 $T/vet.txt; }; done
  step "the callers' index"
  green "the whole package of the callers' index, race" 77 "${RACE[@]}" $RE/...
  grep -E '^ *--- PASS: (TestFilesIn|TestRepoTopologyMutationRetires)' $T/out.txt
  green "the new tests twenty times, race" 200 "${RACE[@]}" -count=20 $RE -run '^(TestFilesInComparesWholeNames|TestRepoTopologyMutationRetiresCoupledRecords)$'
  old internal/reach/reach.go
  { printf 'package reach\n\nimport (\n\t"slices"\n\t"strings"\n)\n\n'; git show "$NEW:internal/reach/reach.go" | sed -n '/^func filesIn(/,/^}/p'; } > $RE/zz_files.go
  red "without the fourth change" "TestRepoTopologyMutationRetiresCoupledRecords TestRepoTopologyMutationRetiresCoupledRecords/a_reference_bound_inside_another_repository" "topology_repo_test.go" $RE/...
  rm $RE/zz_files.go; back
  step "linter"
  export GOMEMLIMIT=9GiB; v=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml); n="golangci-lint-$v-linux-amd64"
  if (cd $T && for f in "$n.tar.gz" "golangci-lint-$v-checksums.txt"; do curl -sSfLO --retry 5 "https://github.com/golangci/golangci-lint/releases/download/v$v/$f" || exit 1; done && grep " $n.tar.gz\$" "golangci-lint-$v-checksums.txt" | sha256sum -c - && tar xzf "$n.tar.gz") &&
     "$T/$n/golangci-lint" run --timeout=30m $RE/... $IX/... > $T/lint.txt 2>&1; then result "linter $v" PASS; else result "linter $v" FAIL; tail -40 $T/lint.txt; fi ;;
2)
  step "the saves"
  NAME=TestRenamingSaveShowsTheCallerItBoundInAnotherRepository
  green "the new test of a renaming save twenty times, race" 20 "${RACE[@]}" -count=20 $IX -run "^$NAME\$"
  old internal/reach/reach.go
  red "the new test of a renaming save without the fourth change" "$NAME" "the impact answer misses the caller that the save bound" $IX -run "^$NAME\$"
  back
  green "the related tests of the indexer, race" 80 -timeout 40m "${RACE[@]}" $IX -run 'VanishedNames|RenamingSave|Catchup|CatchUp|Interleave|Coupling|Topology|Impact|WriteRefused|Refus|Rename|IncrementalReindexRepo' ;;
esac
step "end, code $bad"; exit $bad
