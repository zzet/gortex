#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=f61be71d052554861484ff128a841c49ec5aea80
pin=351c7d1468a07ee26dfbd2f2d61b14c8e01d35c9
test "$(go env GOOS)" = windows
git fetch -q origin +refs/pull/3723/head:refs/remotes/pr/3723
test "$(git rev-parse refs/remotes/pr/3723)" = "$pin"
work="$RUNNER_TEMP/exact-torn-checkout"
git worktree add -q --detach "$work" "$base"
cd "$work"
git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-edit "$pin"
test "$(git rev-parse HEAD^{tree})" = 080d83b8a0740ccfc7150cc7dfc1506096bbfb2c
git diff --check "$base" HEAD
common=(-trimpath -race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
for shard in 1 2; do
  go test "${common[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run '^Test(Coordinator(SharesLaneAfterTornBuild|RebuildsOnceWhenTheWorkingTreeMoves|KeepsThePreviousRouteWhenEveryBuildIsTorn|SweepCollectsATornAttempt)|DirtyChildTornBuild|TornBuildNever|ViewBuildGate|Planning.*|Checkout(Fresh|Motion|Refresh|Cycle).*|ByteMutationHandoffDrainsAttempt)' -count=1 -timeout 45m -v | tee "$RUNNER_TEMP/torn-checkout-$shard.log"
done
grep -q '^--- PASS: TestCoordinatorSharesLaneAfterTornBuild' "$RUNNER_TEMP"/torn-checkout-*.log
printf 'RESULT native Windows torn checkout lane and previous-route sharded regression %s\n' "$pin"
