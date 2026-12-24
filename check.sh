#!/bin/bash
# The contracts of a commit that isn't checked out: their text comes from Git if the disk and the memory don't have it.
# Part 1: format, vet of both halves, lint, the new tests 5 times with race, and once with each of the two changes taken out.
# Parts 2 and 3: all tests of internal/indexer, as CI runs them. Part 4: the contract tests of internal/mcp.
set -uo pipefail
BASE=0552727ae220c8ce18422cd96fd4fe17422e695f NEW=$(git rev-parse HEAD^)
RACE=(-race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
echo "tested: $NEW on $BASE"; git diff --stat "$BASE" "$NEW"
short() { sed -E 's/^(.{500}).{300,}(.{500})$/\1 [...] \2/'; }
half() {
  TEST_RACE=true GORTEX_TEST_DEEP=1 go run ./scripts/ci-test --partition "indexer:$1/2" > /tmp/half.log 2>&1; echo "RESULT all tests of internal/indexer, half $1: exit $?, $((SECONDS / 60)) minutes"
  grep -E '^(ok|FAIL|---? FAIL|panic:)|DATA RACE|^ +--- FAIL' /tmp/half.log | sort | uniq -c | head -40; tail -25 /tmp/half.log | cut -c1-400
  F=$(grep -oE '^--- FAIL: Test[A-Za-z0-9_]+' /tmp/half.log | awk '{print $3}' | sort -u | paste -sd'|' -)
  if [ -n "$F" ]; then
    grep -n -m 12 -A25 -E 'Error Trace|panic:|DATA RACE' /tmp/half.log | short | head -150
    go test "${RACE[@]}" -tags="gortex_indexer_sharded,gortex_indexer_shard$1" -count=5 -timeout=30m -v -run "^($F)\$" ./internal/indexer > /tmp/again.log 2>&1; echo "RESULT the failed tests alone, 5 times: exit $?"
    grep -E '^--- ' /tmp/again.log | sed 's/ (.*//' | sort | uniq -c
  fi
}
case "${PART:-1}" in
1)
  echo "RESULT gofmt: $(gofmt -s -l $(git diff --name-only "$BASE" "$NEW") | tr '\n' ' ')(empty is right)"
  gofmt -s -d $(git diff --name-only "$BASE" "$NEW") | head -60
  for h in 1 2; do go vet -tags="gortex_indexer_sharded,gortex_indexer_shard$h" ./internal/indexer; echo "RESULT vet, half $h: exit $?"; done
  T='^(TestContractsOfACommitWhoseFilesLeftTheDisk|TestContractCommitTextIsReadFromGitOnlyWhenNeeded|TestContractCommitSource|TestContractSchedulerAsksForACommitAgain)$'
  # run <name> <times>
  run() {
    go test -c -o "/tmp/$1" "${RACE[@]}" ./internal/indexer || { echo "RESULT BAD build of $1"; return 1; }
    (cd internal/indexer && "/tmp/$1" -test.run "$T" -test.count="$2" -test.v -test.timeout=30m > "/tmp/$1.log" 2>&1); echo "RESULT $1, $2 times: exit $?"
    grep -E '^ *--- ' "/tmp/$1.log" | sed 's/ (.*//' | sort | uniq -c
    grep -n -m 12 -A25 -E 'Error Trace|panic:|DATA RACE' "/tmp/$1.log" | short | head -150
  }
  run with 5
  grep -E '^ *--- ' /tmp/with.log | head -4
  # Without the text from Git: every view counts as one of a checkout.
  sed -i 's/if prepared == nil || prepared.handoff.CheckoutRouteEpoch != 0/if true || prepared == nil || prepared.handoff.CheckoutRouteEpoch != 0/' internal/indexer/contract_commit_source.go
  git diff --quiet && echo "RESULT BAD nothing taken out"; echo "the first three have to fail now:"; run without-git 1; git checkout -q -- internal/indexer
  git checkout -q "$BASE" -- internal/indexer/contract_analysis_scheduler.go
  echo "only the scheduler's test has to fail now:"; run without-scheduler 1; git checkout -q "$NEW" -- internal/indexer
  GOMEMLIMIT=9GiB go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run --timeout=25m ./internal/indexer/... > /tmp/lint.log 2>&1; echo "RESULT lint: exit $?"; tail -30 /tmp/lint.log | cut -c1-300 ;;
2|3) half $((PART - 1)) ;;
4)
  go test "${RACE[@]}" -count=1 -timeout=45m -v -run 'Contract|ApiImpact|APIImpact' ./internal/mcp > /tmp/mcp.log 2>&1; echo "RESULT contract tests of internal/mcp: exit $?; $(grep -c '^--- PASS' /tmp/mcp.log) passed, $(grep -c '^--- FAIL' /tmp/mcp.log) failed"
  grep -E '^ *--- FAIL|DATA RACE|panic:' /tmp/mcp.log | head -40; grep -n -m 12 -A25 -E 'Error Trace|panic:|DATA RACE' /tmp/mcp.log | short | head -150; tail -5 /tmp/mcp.log | cut -c1-300 ;;
esac
echo "RESULT part ${PART:-1} is done"
