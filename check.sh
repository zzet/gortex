#!/bin/bash
# The tests of the packages that this commit touches or that merge its answers. Part 1: the new tests, the first one also without the change, and the
# packages query and daemon. Parts 2 and 3: the package mcp, in two halves as in CI.
set -uo pipefail
PART=${PART:-1}
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
echo "commit under test: $(git rev-parse HEAD^), $(git log -1 --format=%s HEAD^)"; go version
bad=0
run() { local t=$SECONDS; echo "== $*"; "$@" > out.txt 2>&1; local rc=$?; grep -E '^(ok|FAIL|---|panic)|^    --- FAIL|Error:|Error Trace|_test.go:[0-9]+' out.txt | grep -v '^--- SKIP' | tail -60; echo "code $rc after $((SECONDS - t)) s"; return $rc; }
if [ "$PART" = 1 ]; then
  run go vet ./internal/query ./internal/mcp || bad=1
  run go test -trimpath -count=1 -v -run 'TestFindNameOnlyCandidates|TestAttachNameOnly' ./internal/query || bad=1
  run go test -trimpath -count=1 -v -run 'NameOnly|TestFindUsages_CountsOpen' ./internal/mcp || bad=1
  sed -i 's/IncludeRows: expandCandidates, ValueUses: true/IncludeRows: expandCandidates/' internal/mcp/tools_core.go
  [ "$(git diff --name-only | tr '\n' ' ')" = "internal/mcp/tools_core.go " ] || { echo "RESULT: BAD, the change was not taken out"; exit 1; }
  if run go test -trimpath -count=1 -v -run 'TestFindUsages_CountsOpenReadsAndWrites' ./internal/mcp; then echo "RESULT without the change: BAD, the test passes"; bad=1
  elif [ "$(grep -c 'Messages:.*the open read and the open write are counted' out.txt)" = 2 ]; then echo "RESULT without the change: PASS, the test fails because nothing is counted, for both languages"
  else sed -n 1,60p out.txt; echo "RESULT without the change: BAD, the test fails for another reason"; bad=1; fi
  git checkout -q -- internal/mcp/tools_core.go
  run go test -trimpath -race -count=1 ./internal/query ./internal/daemon || bad=1
else
  run go test -trimpath -count=1 -timeout 40m -tags "gortex_mcp_sharded gortex_mcp_shard$((PART - 1))" ./internal/mcp || bad=1
fi
[ $bad = 0 ] && echo "RESULT part $PART: PASS" || echo "RESULT part $PART: FAIL"
exit $bad
