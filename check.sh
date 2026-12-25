#!/bin/bash
# The second try of an overtaken find_usages question gets a window of its own.
# Part 1: format, vet, linter; the tests without the change (the two new rows must fail, nothing else) and with it, 5 times with the race detector.
# Parts 2 and 3: the package mcp in two halves, with the race detector, as in CI.
set -uo pipefail
PART=${PART:-1}
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
echo "commit under test: $(git rev-parse HEAD^), $(git log -1 --format=%s HEAD^)"; go version
bad=0
run() { local t=$SECONDS; echo "== $*"; "$@" > out.txt 2>&1; local rc=$?; grep -E '^(ok|FAIL|---|panic)|--- (FAIL|PASS)|Error:|Error Trace|Messages:|DATA RACE|_test.go:[0-9]+|^internal/.*go:[0-9]+|issues' out.txt | grep -v -- '--- SKIP' | cut -c1-420 | tail -${SHOW:-70}; echo "code $rc after $((SECONDS - t)) s"; return $rc; }
if [ "$PART" = 1 ]; then
  C="internal/mcp/late_summary_projection_retry.go internal/mcp/projected_source_retry.go"
  X=$(gofmt -l $(git diff --name-only HEAD^^ HEAD^ -- '*.go')); [ -z "$X" ] && echo "format: clean" || { echo "format: $X"; gofmt -d $X | head -60; bad=1; }
  for h in 1 2; do run go vet -tags "gortex_mcp_sharded gortex_mcp_shard$h" ./internal/mcp || bad=1; done
  T='TestFindUsagesSelectsAgainWhenOvertaken'
  git checkout -q HEAD^^ -- $C || exit 1
  echo "without the change: $(git diff --cached --name-only HEAD | wc -l) files taken back"
  run go test -trimpath -count=1 -v -run "$T" ./internal/mcp
  f=$(grep -cE '^    --- FAIL: .*/query/raw/window_spent/(saved_again|taken_over)' out.txt); a=$(grep -cE '^    --- FAIL: ' out.txt); p=$(grep -cE '^    --- PASS: ' out.txt)
  if [ "$f" = 2 ] && [ "$a" = 2 ] && [ "$p" = 10 ]; then echo "RESULT without the change: as expected, both new rows fail, the other 10 pass"; else echo "RESULT without the change: BAD, new rows failed $f of 2, failed in all $a, passed $p of 10"; bad=1; fi
  grep -E 'place=query .*calls=1 .*projection_superseded' out.txt | cut -c1-260 | tail -3
  git checkout -q HEAD -- $C || exit 1
  run go test -trimpath -race -count=5 -v -run "$T" ./internal/mcp || bad=1
  echo "RESULT with the change, 5 times: $(grep -cE '^    --- PASS: ' out.txt) of 60 passed, the new rows $(grep -cE '^    --- PASS: .*/window_spent/' out.txt) of 10"
  grep -E '^    --- PASS: .*/window_spent/' out.txt | tail -2
  run go test -trimpath -race -count=1 -v -run 'TestFindUsages|TestLinkedPendingFindUsages|TestRegisteredCallers|TestCallers|TestReadToolsType|FreshRead' ./internal/mcp || bad=1
  echo "RESULT neighbours: $(grep -cE '^--- PASS: ' out.txt) passed, $(grep -cE '^--- FAIL: ' out.txt) failed"
  t=$SECONDS; go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 > lint.txt 2>&1 || { tail -5 lint.txt; bad=1; }
  echo "linter built after $((SECONDS - t)) s"
  GOMEMLIMIT=6GiB GOGC=50 run "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m ./internal/mcp/... && echo "RESULT linter: clean" || { echo "RESULT linter: BAD"; bad=1; }
else
  export TEST_RACE=true GORTEX_TEST_DEEP=1
  SHOW=120 run go run ./scripts/ci-test --partition mcp:$((PART - 1))/2 || bad=1
fi
[ $bad = 0 ] && echo "RESULT part $PART: PASS" || echo "RESULT part $PART: FAIL"
exit $bad
