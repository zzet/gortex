#!/bin/bash
# A save whose relations start in a later hold keeps the certificate of the JS/TS resolution inputs.
# Part 1: format, vet of both halves, the new tests 5 times, then once each with three wrong versions of the condition.
# Parts 2 and 3: all tests of internal/indexer, as CI runs them. Part 4: lint, and the tests around parked saves and resolution.
set -uo pipefail
BASE=6f7a4099012a1ca83413e0f4d5f8adb08108b436 NEW=$(git rev-parse HEAD^)
RACE=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
F=internal/indexer/catchup_carry.go
echo "tested: $NEW on $BASE"; git diff --stat "$BASE" "$NEW"
short() { sed -E 's/^(.{500}).{300,}(.{500})$/\1 [...] \2/'; }
half() {
  TEST_RACE=true GORTEX_TEST_DEEP=1 go run ./scripts/ci-test --partition "indexer:$1/2" > /tmp/half.log 2>&1; echo "RESULT all tests of internal/indexer, half $1: exit $?, $((SECONDS / 60)) minutes"
  grep -E '^(ok|FAIL|---? FAIL|panic:)|DATA RACE|^ +--- FAIL' /tmp/half.log | sort | uniq -c | head -40; tail -25 /tmp/half.log | cut -c1-400
  N=$(grep -oE '^--- FAIL: Test[A-Za-z0-9_]+' /tmp/half.log | awk '{print $3}' | sort -u | paste -sd'|' -)
  if [ -n "$N" ]; then
    grep -n -m 12 -A25 -E 'Error Trace|panic:|DATA RACE' /tmp/half.log | short | head -150
    go test "${RACE[@]}" -tags="gortex_indexer_sharded,gortex_indexer_shard$1" -count=5 -timeout=30m -v -run "^($N)\$" ./internal/indexer > /tmp/again.log 2>&1; echo "RESULT the failed tests alone, 5 times: exit $?"
    grep -E '^--- ' /tmp/again.log | sed 's/ (.*//' | sort | uniq -c
  fi
}
case "${PART:-1}" in
1)
  echo "RESULT gofmt: $(gofmt -s -l $(git diff --name-only "$BASE" "$NEW") | tr '\n' ' ')(empty is right)"
  for h in 1 2; do go vet -tags="gortex_indexer_sharded,gortex_indexer_shard$h" ./internal/indexer; echo "RESULT vet, half $h: exit $?"; done
  T='^(TestParkedCatchupKeepsResolutionCertificate|TestParkedCatchupLeavesSettledResolutionAlone|TestInputsChangedWhileParkedAreRead)$'
  build() { go test -c -tags=gortex_indexer_sharded,gortex_indexer_shard2 -o "/tmp/$1" "${RACE[@]}" ./internal/indexer || { echo "RESULT BAD build of $1"; exit 1; }; }
  run() { # name, times, title
    build "$1"
    (cd internal/indexer && "/tmp/$1" -test.run "$T" -test.count="$2" -test.v -test.timeout=20m > "/tmp/$1.log" 2>&1); echo "RESULT $3, $2 times: exit $?"
    grep -E '^ *--- ' "/tmp/$1.log" | sed 's/ (.*//' | sort | uniq -c
    grep -n -m 12 -A16 -E 'Error Trace|panic:|DATA RACE' "/tmp/$1.log" | short | cut -c1-300 | head -120
  }
  run with 5 "with the change"
  git checkout -q "$BASE" -- $F
  run without 1 "without the change; all but the tests of settled work have to fail"
  git checkout -q "$NEW" -- $F
  sed -i 's/^\tif clean && work.parked && work.batch.resolutionFenced && settled {$/\tsettled = false\n&/' $F; git diff --stat -- $F
  run always 1 "always writing the certificate; the tests of settled work have to fail"
  git checkout -q "$NEW" -- $F
  sed -i 's/^\t\/\/ Another pass that ran while this work was parked wrote a certificate or$/\tif now, err := discoverResolutionInputs(idx.rootPath, nil); err == nil {\n\t\tresolution.inputs = now\n\t}\n&/' $F; git diff --stat -- $F
  run disk 1 "certifying what the checkout holds now; the test where the catch-up finishes first has to fail"
  git checkout -q "$NEW" -- $F ;;
2|3) half $((PART - 1)) ;;
4)
  GOMEMLIMIT=9GiB go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run --timeout=25m ./internal/indexer/... > /tmp/lint.log 2>&1; echo "RESULT lint: exit $?"; tail -30 /tmp/lint.log | cut -c1-300
  for h in 1 2; do
    go test "${RACE[@]}" -tags="gortex_indexer_sharded,gortex_indexer_shard$h" -count=1 -timeout=60m -v -run 'catchup|Catchup|Carry|Parked|Resolution' ./internal/indexer > /tmp/part.log 2>&1; echo "RESULT tests around parked saves and resolution, half $h: exit $?; $(grep -c '^--- PASS' /tmp/part.log) passed, $(grep -c '^--- FAIL' /tmp/part.log) failed, $((SECONDS / 60)) minutes"
    grep -E '^ *--- FAIL|DATA RACE|panic:' /tmp/part.log | head -40; grep -n -m 12 -A25 -E 'Error Trace|panic:|DATA RACE' /tmp/part.log | short | head -150; tail -3 /tmp/part.log | cut -c1-300
  done ;;
esac
echo "RESULT part ${PART:-1} is done"
