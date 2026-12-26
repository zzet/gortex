#!/usr/bin/env bash
# The whole Windows test suite of a branch, one package group per part, with the
# same settings as a pull request: no race detector, heavy tests in short form.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
groups=(indexer:1/2 indexer:2/2 mcp store rest)
group=${groups[$((PART - 1))]}
log=$RUNNER_TEMP/ci-test.log
TEST_RACE=false TEST_WINDOWS=true TEST_TARGET=windows-latest GORTEX_TEST_DEEP=0 go run ./scripts/ci-test --partition "$group" > "$log" 2>&1
code=$?
grep -vE 'store_sqlite: |^=== |"level":"(debug|info)"|--- PASS' "$log" | tail -n 1500
echo "== failed tests, with the lines before them"
grep -vE 'store_sqlite: |^=== |"level":"(debug|info)"' "$log" | grep -B 40 -A 6 -- '--- FAIL' | tail -n 400
if [ "$code" = 0 ]; then
	echo "RESULT ok   $group: exit 0"
else
	echo "RESULT BAD  $group: exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"
fi
exit "$code"
