#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=a3932c91ef162af746d79add4e4d28024e7fd89f
stage=e24affdbc5dceb22db58b1db98c694a0a51dca5b
git fetch -q origin +refs/pull/3595/head:refs/remotes/validation/stage
test "$(git rev-parse refs/remotes/validation/stage)" = "$stage"
test "$(git rev-parse "$stage^{tree}")" = 0015cc4a7276785dfe9652d12af0fec5afacf559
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
    go test -trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false -tags "$tags" ./internal/mcp -run "$testcases" -count=1 -timeout 15m -v > "$RUNNER_TEMP/$label-$attempt.log" 2>&1
    code=$?
    set -e
    printf 'RECEIPT TEST %s %s exit=%s\n' "$label" "$attempt" "$code"
    if [ "$code" = 0 ]; then
      grep -E '^--- PASS: Test|^ok[[:space:]]' "$RUNNER_TEMP/$label-$attempt.log"
    else
      grep -EA 9 'Error Trace:|^--- FAIL:' "$RUNNER_TEMP/$label-$attempt.log" | cut -c1-400 | tail -22 || tail -20 "$RUNNER_TEMP/$label-$attempt.log" | cut -c1-350
    fi
  done
done
