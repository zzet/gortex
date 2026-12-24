#!/bin/bash
# An answer that ran out of time says so. That mark got lost if the daemon's working directory was inside a tracked repository.
# part 1: format, vet, the new tests with the change, and without it (then each of them has to fail); the older tests about marks and paths
# part 2: the whole package, as a pull request runs it
# The commit under test is the parent of this branch's own commit. Runs on Linux and on Windows.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
C=$(git rev-parse HEAD^); echo "tested commit $(git log -1 --format='%H %s' "$C")"
WIN=; case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) WIN=1 ;; esac
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false); [ -z "$WIN" ] || RACE=()
CHANGED="internal/mcp/tools_fileops.go internal/mcp/relation_freshness.go"
NEW="TestPendingMarksDoNotDependOnTheWorkingDirectory TestRelationScopeReadsGraphPathsInTheCheckout TestBusyStoreIsReportedByADaemonInsideTheRepository"
bad=0
if [ "$PART" = 2 ]; then
  log=$(mktemp)
  if [ -n "$WIN" ]; then TEST_RACE=false TEST_WINDOWS=true go run ./scripts/ci-test --partition mcp > "$log" 2>&1; else TEST_RACE=true go run ./scripts/ci-test --partition mcp > "$log" 2>&1; fi
  code=$?
  grep -vE '^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -B 30 -A 6 -- '--- FAIL' | cut -c1-500 | tail -n 300
  tail -5 "$log" | cut -c1-400
  if [ $code = 0 ]; then echo "RESULT ok   the whole package: $(grep -c -- '--- PASS' "$log") tests listed as passed"; echo "RESULT all good"
  else echo "RESULT BAD the whole package: exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"; fi
  exit $code
fi
if [ -z "$WIN" ]; then
  f=$(git diff --name-only --diff-filter=AM "$C^" "$C" -- '*.go' | xargs gofmt -l); if [ -z "$f" ]; then echo "RESULT ok   format"; else echo "RESULT BAD format: $f"; bad=1; fi
  if go vet ./internal/mcp > vet.txt 2>&1; then echo "RESULT ok   vet"; else echo "RESULT BAD vet"; tail -40 vet.txt; bad=1; fi
fi
run() { # <times> <tests separated by |> <file for the output>
  go test ${RACE[@]+"${RACE[@]}"} -count="$1" -timeout 25m -v -run "^($2)\$" ./internal/mcp > "$3" 2>&1
}
names=$(echo $NEW | tr ' ' '|')
run 3 "$names" with.txt; rc=$?
grep -E '^ *--- (PASS|FAIL|SKIP)' with.txt | sed -E 's/ \([0-9.]+s\)//' | sort | uniq -c
for t in $NEW; do
  n=$(grep -c "^--- PASS: $t " with.txt)
  if [ "$n" = 3 ]; then echo "RESULT ok   with the change: $t passes 3 of 3 times"; else echo "RESULT BAD with the change: $t passes $n of 3 times"; bad=1; fi
done
[ $rc = 0 ] || { bad=1; grep -vE '^=== |^\{' with.txt | grep -B2 -A16 -E '_test.go:[0-9]+|panic|FAIL|cannot|undefined' | cut -c1-600 | head -150; }
git checkout -q "$C^" -- $CHANGED
run 1 "$names" without.txt
grep -E '^ *--- (PASS|FAIL|SKIP)' without.txt | sed -E 's/ \([0-9.]+s\)//'
for t in $NEW; do
  if grep -q "^--- FAIL: $t " without.txt; then echo "RESULT ok   without the change: $t fails"; else echo "RESULT BAD without the change: $t does not fail"; bad=1; fi
done
grep -vE '^=== |^\{' without.txt | grep -A8 -E 'Error:' | cut -c1-240 | head -60
git checkout -q "$C" -- $CHANGED
go test ${RACE[@]+"${RACE[@]}"} -count=1 -timeout 25m -v -run 'WorktreePath|RequireFresh|Freshness|Busy|Pending|Relation|LinkedCheckout|SafeDelete' ./internal/mcp > older.txt 2>&1; rc=$?
n=$(grep -c '^--- PASS' older.txt)
if [ $rc = 0 ] && [ "$n" -gt 50 ]; then echo "RESULT ok   $n older tests about marks, paths and relations pass"
else bad=1; echo "RESULT BAD older tests: exit $rc, $n passed, failed: $(grep -oE '^ *--- FAIL: [^ ]+' older.txt | sort -u | tr '\n' ' ')"; grep -vE '^=== |^\{' older.txt | grep -B2 -A14 -E '_test.go:[0-9]+|panic|--- FAIL' | cut -c1-500 | head -120; fi
if [ $bad = 0 ]; then echo "RESULT all good"; else echo "RESULT BAD, see above"; fi
exit $bad
