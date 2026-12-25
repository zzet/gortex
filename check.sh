#!/bin/bash
# A new save overtakes a find_usages question. Part 1: the new tests, first without the change (they must fail with the refusal), then with it.
# Parts 2 and 3: the package mcp in two halves, with the race detector, as in CI.
set -uo pipefail
PART=${PART:-1}
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
echo "commit under test: $(git rev-parse HEAD^), $(git log -1 --format=%s HEAD^)"; go version
bad=0
run() { local t=$SECONDS; echo "== $*"; "$@" > out.txt 2>&1; local rc=$?; grep -E '^(ok|FAIL|---|panic)|--- (FAIL|PASS)|Error:|Error Trace|Messages:|DATA RACE|_test.go:[0-9]+|^internal/.*go:[0-9]+' out.txt | grep -v -- '--- SKIP' | cut -c1-420 | tail -${SHOW:-70}; echo "code $rc after $((SECONDS - t)) s"; return $rc; }
if [ "$PART" = 1 ]; then
  C="internal/mcp/facade_tools.go internal/mcp/late_summary_projection_retry.go internal/mcp/metadata_read_refusal.go internal/mcp/overlay.go internal/mcp/projected_source_retry.go internal/mcp/related_tools_cue.go internal/mcp/server.go internal/mcp/tools_core.go"
  X=$(gofmt -l $(git diff --name-only HEAD^^ HEAD^ -- '*.go')); [ -z "$X" ] && echo "format: clean" || { echo "format: $X"; gofmt -d $X | head -60; bad=1; }
  for h in 1 2; do run go vet -tags "gortex_mcp_sharded gortex_mcp_shard$h" ./internal/mcp || bad=1; done
  T='TestFindUsagesSelectsAgainWhenOvertaken|TestAttachRelatedToolsCue'
  git checkout -q HEAD^^ -- $C || exit 1
  echo "without the change: $(git diff --cached --name-only HEAD | wc -l) files taken back"
  if run go test -trimpath -count=1 -v -run "$T" ./internal/mcp; then echo "RESULT without the change: BAD, the tests pass"; bad=1; fi
  echo "failed: $(grep -cE '^    --- FAIL: TestFindUsagesSelectsAgainWhenOvertaken/(bind|query)/(raw|facade)/(once|every_attempt)' out.txt) of 8, passed: $(grep -cE '^    --- PASS: TestFindUsagesSelectsAgainWhenOvertaken' out.txt) of 1"
  for p in bind query; do echo "RESULT without the change, $p: $(grep -E "place=$p .*calls=1 .*projection_superseded" out.txt | wc -l) questions refused with projection_superseded"; done
  git checkout -q HEAD -- $C || exit 1
  run go test -trimpath -race -count=3 -v -run "$T|TestFindUsages|TestRegisteredCallers|TestCallersRetirement|TestReadToolsType" ./internal/mcp || bad=1
  echo "RESULT with the change, find_usages: $(grep -cE '^    --- PASS: TestFindUsagesSelectsAgainWhenOvertaken' out.txt) of 27 passed"
else
  export TEST_RACE=true GORTEX_TEST_DEEP=1
  SHOW=120 run go run ./scripts/ci-test --partition mcp:$((PART - 1))/2 || bad=1
fi
[ $bad = 0 ] && echo "RESULT part $PART: PASS" || echo "RESULT part $PART: FAIL"
exit $bad
