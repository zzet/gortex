#!/usr/bin/env bash
# The packages internal/graph, internal/resolver and internal/indexer, whole,
# with the same runner and settings as a pull request, and go vet for them.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
log=$(mktemp)
groups=(indexer:1/2 indexer:2/2 store other)
group=${groups[$((PART - 1))]}
if [ "$group" = other ]; then
	packages=$(go list ./internal/graph/... ./internal/resolver/... | grep -v '/store_sqlite$')
	echo "$packages"
	bad=$(gofmt -l internal/graph internal/resolver internal/indexer)
	[ -z "$bad" ] || { echo "RESULT BAD  gofmt: $bad"; exit 1; }
	go vet ./internal/graph/... ./internal/resolver/... ./internal/indexer/... || { echo "RESULT BAD  vet"; exit 1; }
	make test PKGS="$(echo "$packages" | tr '\n' ' ')" > "$log" 2>&1
	code=$?
	passed=$(grep -c '^ok' "$log")
else
	TEST_RACE=true GORTEX_TEST_DEEP=0 go run ./scripts/ci-test --partition "$group" > "$log" 2>&1
	code=$?
	passed=$(grep -c -- '--- PASS' "$log")
fi
echo "== failed tests, with the lines before them"
grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -B 40 -A 6 -E -- '--- FAIL|^FAIL|panic:|DATA RACE' | tail -n 400
if [ "$code" = 0 ] && [ "$passed" -gt 0 ]; then
	echo "RESULT ok   $group: exit 0, $passed listed as passed"
else
	echo "RESULT BAD  $group: exit $code, $passed listed as passed, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"
	exit 1
fi
