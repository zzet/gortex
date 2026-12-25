#!/bin/bash
# A save in a linked worktree whose parse is late publishes the file as soon as the parse is done (HEAD~1).
# The new tests with the time of each one, and the linter.
set -uo pipefail
export LC_ALL=C
step() { echo "== $(date '+%T') $*"; }
echo "processor: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-), $(nproc) of them"; go version
NEW=$(git rev-parse 'HEAD~1'); FIRST=$(git rev-parse "$NEW^1"); T=$(mktemp -d); bad=0; PART=${PART:-1}
echo "commit under test: $NEW"; git log --format='  %h %s' --no-walk=unsorted "$NEW" "$FIRST"
RACE=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
ST=./internal/indexer; M=./internal/mcp
result() { echo "RESULT $1: $2"; [ "$2" = "${2#FAIL}" ] || bad=1; }
around() { grep -E '^ *--- FAIL|^FAIL|panic:' "$1" | head -40; echo "---- the output around the failures"; grep -nE -B25 -A12 '^ *--- FAIL|panic:|\[build failed\]|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:' "$1" | cut -c1-600 | head -300; }
green() { # name, least number of passed tests, arguments
  local n=$1 least=$2 t=$SECONDS; shift 2
  go test -v -count=1 "$@" > $T/out.txt 2>&1; local rc=$? p; p=$(grep -c '^ *--- PASS' $T/out.txt)
  if [ $rc = 0 ] && [ "$p" -ge "$least" ]; then result "$n" "PASS, $p passed, $(grep -c '^ *--- SKIP' $T/out.txt) skipped, $((SECONDS-t)) s"
  else result "$n" "FAIL, code $rc, $p passed, $((SECONDS-t)) s"; around $T/out.txt; fi
}
step "format, vet"
out=$(git diff --name-only "$FIRST" "$NEW" -- '*.go' | xargs gofmt -l); [ -z "$out" ] && result format PASS || result format "FAIL, $out"
go vet $ST $M > $T/vet.txt 2>&1 && result "vet" PASS || { result "vet" FAIL; head -40 $T/vet.txt; }
step "the new tests"
green "the new tests, ten times, race" 70 "${RACE[@]}" -timeout 30m -count=10 $ST $M -run '^(TestLinkedReadsFindASaveParsedAfterItsDeadline|TestLateParseNeverPublishesOutdatedText|TestLateProjectionReplacesOnlyTheOwnerItSaw|TestProjectWriteLateDeliversAfterTheDeadline)$'
sed -nE 's/^ *--- PASS: ([^ ]+) \(([0-9.]+)s\)$/\1 \2/p' $T/out.txt | sort -k1,1 -k2,2n | awk '{n[$1]++; s[$1]+=$2; m[$1]=$2} END {for (t in n) printf "  %-75s %d times, mean %.2f s, longest %.2f s\n", t, n[t], s[t]/n[t], m[t]}' | sort
grep -E '^ok ' $T/out.txt
MAX=$(sed -nE 's/^--- PASS: [^ ]+ \(([0-9.]+)s\)$/\1/p' $T/out.txt | sort -n | tail -1)
awk -v m="${MAX:-999}" 'BEGIN {exit !(m <= 20)}' && result "time of the slowest new test, at most 20 s with the race detector" "PASS, $MAX s" || result "time of the slowest new test, at most 20 s with the race detector" "FAIL, $MAX s"
step "linter"
  export GOMEMLIMIT=9GiB; v=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml); n="golangci-lint-$v-linux-amd64"
  if (cd $T && for f in "$n.tar.gz" "golangci-lint-$v-checksums.txt"; do curl -sSfLO --retry 5 "https://github.com/golangci/golangci-lint/releases/download/v$v/$f" || exit 1; done && grep " $n.tar.gz\$" "golangci-lint-$v-checksums.txt" | sha256sum -c - && tar xzf "$n.tar.gz") &&
     "$T/$n/golangci-lint" run --timeout=30m $ST/... $M/... > $T/lint.txt 2>&1; then result "linter $v" PASS; else result "linter $v" FAIL; tail -40 $T/lint.txt; fi
step "end, code $bad"; exit $bad
