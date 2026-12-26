#!/usr/bin/env bash
# The whole Windows test suite of a branch, one package group per part, with the
# same settings as a pull request: no race detector, heavy tests in short form.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
groups=(indexer:1/2 indexer:2/2 mcp store rest)
group=${groups[$((PART - 1))]}
log=$(mktemp)
# One part here is more than a part in CI, so the runner is built with a longer
# time limit; the tested source stays as it is.
runner=$(mktemp -d)/ci-test.exe
sed -i.bak -E 's/^([[:space:]]*testBudget[[:space:]]*=) 45 \* time\.Minute/\1 110 * time.Minute/' internal/citest/runner.go
grep -qE 'testBudget +=  ?110' internal/citest/runner.go || { echo "RESULT BAD  the time limit was not found"; exit 2; }
go build -o "$runner" ./scripts/ci-test || exit 2
mv internal/citest/runner.go.bak internal/citest/runner.go
git diff --quiet || { echo "RESULT BAD  the source is not as it was"; git status --short | head; exit 2; }
TEST_RACE=false TEST_WINDOWS=true GORTEX_TEST_DEEP=0 "$runner" --partition "$group" > "$log" 2>&1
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
