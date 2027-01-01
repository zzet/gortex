#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
case "$PART" in
  1) pin=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e;;
  2) pin=9b34505bd31df60cee09075f279316e9e8cafcda;;
  3) pin=6078d189758823ad2288b4295e0da2d58380628e;;
  *) exit 2;;
esac
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
races=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
tags=gortex_mcp_sharded,gortex_mcp_shard1
go test "${races[@]}" -c -tags "$tags" -o "$RUNNER_TEMP/mcp.test" ./internal/mcp
focus='^(TestCleanLinkedPersistedSourceMatchedReceiptAvoidsHeldExtractor|TestSharedReceiptCallersWaitForFreshRelationsWithinOriginalDeadline)$'
mkdir -p "$RUNNER_TEMP/runs"
cd internal/mcp
for repetition in 1 2 3 4 5 6; do
  dir="$RUNNER_TEMP/runs/$repetition"
  mkdir -p "$dir"
  if TMPDIR="$dir" "$RUNNER_TEMP/mcp.test" -test.run "$focus" -test.v -test.timeout=2m > "$dir/output" 2>&1; then
    printf 'REPEAT %s %s PASS\n' "$pin" "$repetition"
  else
    printf 'REPEAT %s %s FAIL\n' "$pin" "$repetition"
  fi
  grep -E '^--- (PASS|FAIL):|expected:|actual  :|could not be applied' "$dir/output"
done
printf 'RESULT exact freshness test comparisons recorded %s\n' "$pin"
