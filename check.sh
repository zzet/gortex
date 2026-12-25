#!/usr/bin/env bash
# The four large test groups of a commit one per part, with the same runner and settings as the full suite: on Linux with
# the race detector and the full-scale workloads, on Windows without.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
groups=(indexer:1/2 indexer:2/2 mcp store)
group=${groups[$((PART - 1))]}
log=$(mktemp)
if [ "$RUNNER_OS" = Windows ]; then export TEST_WINDOWS=true GORTEX_TEST_DEEP=0; else export TEST_RACE=true GORTEX_TEST_DEEP=1; fi
grep -q "func addedMember(" internal/indexer/incremental_resolve.go || { echo "RESULT BAD the change is not in there"; exit 1; }
go run ./scripts/ci-test --partition "$group" > "$log" 2>&1
code=$?
passed=$(grep -c -- '--- PASS' "$log")
cat "$log"
echo "== failed tests, with the lines before them"
grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -B 40 -A 6 -- '--- FAIL' | tail -n 400
if [ "$code" = 0 ]; then
	echo "RESULT ok   $RUNNER_OS $group: exit 0, $passed tests listed as passed"
else
	echo "RESULT BAD  $RUNNER_OS $group: exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"
fi
exit "$code"
