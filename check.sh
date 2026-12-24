#!/bin/bash
# A save whose relations start in a later hold keeps the certificate of the JS/TS resolution inputs, on Windows.
# Parts 1 and 2: all tests of internal/indexer, as CI runs them.
set -uo pipefail
echo "tested: $(git rev-parse HEAD^)"
short() { sed -E 's/^(.{500}).{300,}(.{500})$/\1 [...] \2/'; }
TEST_RACE=false TEST_WINDOWS=true GORTEX_TEST_DEEP=0 go run ./scripts/ci-test --partition "indexer:$PART/2" > half.log 2>&1; echo "RESULT Windows, all tests of internal/indexer, half $PART: exit $?, $((SECONDS / 60)) minutes"
grep -E '^(ok|FAIL|---? FAIL|panic:)|^ +--- FAIL' half.log | sort | uniq -c | head -40; tail -25 half.log | cut -c1-400
F=$(grep -oE '^--- FAIL: Test[A-Za-z0-9_]+' half.log | awk '{print $3}' | sort -u | paste -sd'|' -)
if [ -n "$F" ]; then
  grep -n -m 12 -A25 -E 'Error Trace|panic:' half.log | short | head -150
  go test -tags="gortex_indexer_sharded,gortex_indexer_shard$PART" -count=5 -timeout=30m -v -run "^($F)\$" ./internal/indexer > again.log 2>&1; echo "RESULT Windows, the failed tests alone, 5 times: exit $?"
  grep -E '^--- ' again.log | sed 's/ (.*//' | sort | uniq -c
fi
echo "RESULT part $PART is done"
