#!/bin/bash
# A call whose declaration disappears and comes back is linked again.
# Part 1: format, vet, linter; the new test without the change (its rows about returning declarations must fail, the others pass) and with it.
# Part 2: the packages graph and resolver, with the race detector. Parts 3 and 4: the package indexer in two halves, as in CI.
set -uo pipefail
PART=${PART:-1}
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
echo "commit under test: $(git rev-parse HEAD^), $(git log -1 --format=%s HEAD^)"; go version
bad=0
run() { local t=$SECONDS; echo "== $*"; "$@" > out.txt 2>&1; local rc=$?; grep -E '^(ok|FAIL|---|panic)|--- (FAIL|PASS)|Error:|Error Trace|Messages:|DATA RACE|_test.go:[0-9]+|^internal/.*go:[0-9]+|issues' out.txt | grep -v -- '--- SKIP' | grep -v -- '^ *--- PASS' | cut -c1-420 | tail -${SHOW:-90}; echo "code $rc after $((SECONDS - t)) s"; return $rc; }
case $PART in
1)
  X=$(gofmt -l $(git diff --name-only HEAD^^ HEAD^ -- '*.go')); [ -z "$X" ] && echo "format: clean" || { echo "format: $X"; gofmt -d $X | head -60; bad=1; }
  run go vet ./internal/graph ./internal/resolver || bad=1
  for h in 1 2; do run go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" ./internal/indexer || bad=1; done
  C=$(git diff --name-only HEAD^^ HEAD^ -- '*.go' | grep -v _test.go)
  T=TestReturningDeclarationGetsItsCallsBack
  git checkout -q HEAD^^ -- $C || exit 1
  echo "without the change: $(git diff --cached --name-only HEAD | wc -l) files taken back"
  run go test -trimpath -count=1 -v -run "$T" ./internal/indexer
  f=$(grep -E '^    --- FAIL: ' out.txt | grep -vc now); a=$(grep -cE '^    --- FAIL: ' out.txt); p=$(grep -cE '^    --- PASS: ' out.txt)
  if [ "$f" = 6 ] && [ "$a" = 6 ] && [ "$p" = 4 ]; then echo "RESULT without the change: as expected, 6 rows fail and 4 pass"; else echo "RESULT without the change: BAD, $f of 6 fail as expected, $a fail in all, $p of 4 pass"; bad=1; fi
  git checkout -q HEAD -- $C || exit 1
  run go test -trimpath -race -count=3 -v -run "$T" ./internal/indexer || bad=1
  echo "RESULT with the change, 3 times: $(grep -cE '^    --- PASS: ' out.txt) of 30 passed"
  t=$SECONDS; go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 > lint.txt 2>&1 || { tail -5 lint.txt; bad=1; }
  echo "linter built after $((SECONDS - t)) s"
  GOMEMLIMIT=6GiB GOGC=50 run "$(go env GOPATH)/bin/golangci-lint" run --timeout=20m ./internal/graph/... ./internal/resolver/... ./internal/indexer/... && echo "RESULT linter: clean" || { echo "RESULT linter: BAD"; bad=1; }
  ;;
2) SHOW=120 run make test PKGS="./internal/graph/ ./internal/resolver/" || bad=1 ;;
*) TEST_RACE=true GORTEX_TEST_DEEP=1 SHOW=150 run go run ./scripts/ci-test --partition indexer:$((PART - 2))/2 || bad=1 ;;
esac
[ $bad = 0 ] && echo "RESULT part $PART: PASS" || echo "RESULT part $PART: FAIL"
exit $bad
