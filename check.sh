#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
export GORTEX_TEST_DEEP=1
base=5229fe292a31c25e694decf83f4da476fd2c3b33
stage=2485f9063464167673a064ed3ccefeb1478fe0cd
git fetch -q origin +refs/heads/staging/community-20270101-b85:refs/remotes/validation/stage
test "$(git rev-parse refs/remotes/validation/stage)" = "$stage"
test "$(git rev-parse "$stage^{tree}")" = 56f1bbdc7d39b9a23d4e17f401ccab1450368030
case "$PART" in
  1) order=(base stage) ;;
  2) order=(stage base) ;;
  *) exit 2 ;;
esac
testcases='^(TestSharedFileOwnReceiptsReachExactRelationsAtFourEditsPerSecond|TestSharedReceiptCallersWaitForFreshRelationsWithinOriginalDeadline)$'
tags='gortex_mcp_sharded,gortex_mcp_shard1'
for label in "${order[@]}"; do
  case "$label" in base) pin=$base ;; stage) pin=$stage ;; esac
  dir="$RUNNER_TEMP/receipt-$label"
  git worktree add -q --detach "$dir" "$pin"
  cd "$dir"
  for attempt in 1 2 3; do
    set +e
    go test -trimpath -race -cover -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false -tags "$tags" ./internal/mcp -run "$testcases" -count=1 -timeout 15m -v > "$RUNNER_TEMP/$label-$attempt.log" 2>&1
    code=$?
    set -e
    printf 'RECEIPT TEST %s %s exit=%s\n' "$label" "$attempt" "$code"
    if [ "$code" = 0 ]; then
      grep -E '^--- PASS: Test|^ok[[:space:]]' "$RUNNER_TEMP/$label-$attempt.log"
    else
      tail -n 100 "$RUNNER_TEMP/$label-$attempt.log"
    fi
  done
done
