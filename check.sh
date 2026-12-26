#!/usr/bin/env bash
# The release branch merged into main: part 1 vet and lint, part 2 resolver and graph tests, parts 3 to 5 the other groups.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" GORTEX_TEST_DEEP=0
case $PART in
1)
	gofmt -l cmd internal scripts
	go vet ./... 2>&1 | grep -v '^#' | tail -n 60; code=${PIPESTATUS[0]}; echo "RESULT vet exit $code"; exit "$code";;
2)
	go test -trimpath ./internal/resolver/... ./internal/graph/ ./internal/agents/... 2>&1 | grep -vE 'store_sqlite: |^=== ' | tail -n 200; code=${PIPESTATUS[0]}; echo "RESULT resolver, graph, agents exit $code"; exit "$code";;
*)
	groups=(indexer:1/2 indexer:2/2 mcp); group=${groups[$((PART - 3))]}; log=$(mktemp)
	TEST_RACE=false go run ./scripts/ci-test --partition "$group" > "$log" 2>&1; code=$?
	grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -B 40 -A 6 -- '--- FAIL' | tail -n 500; tail -n 15 "$log"
	echo "RESULT $group exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"; exit "$code";;
esac
