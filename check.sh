#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=a3932c91ef162af746d79add4e4d28024e7fd89f
case "$PART" in
  1|2) pr=3722; pin=f8d44b30cf44b4d3e9efd6a84b037ce3b73f9b77; packages=(./internal/parser/languages ./internal/resolver/... ./internal/indexer/...); focus='Rust.*(Import|Call|Use|Glob)|SaveFollowsRust';;
  3|4) pr=3723; pin=351c7d1468a07ee26dfbd2f2d61b14c8e01d35c9; packages=(./internal/indexer/...); focus='Coordinator.*(Torn|WorkingTreeMoves|Route)|DirtyChildTornBuild|TornBuildNever|RefreshTicketCycle|A(FailedBackgroundCycle|bandonedBackgroundBuilds|BackgroundCycleStepsAside|BackgroundBuild|Save|TicketCycle|RefreshSample)|CheckoutRefreshCarriedTicket|ViewBuildGate|ByteMutation|RehomeTo|CheckoutRehome|RecomposeOverAdvancedBase';;
  *) exit 2;;
esac
git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pr/$pr"
test "$(git rev-parse "refs/remotes/pr/$pr")" = "$pin"
work="$RUNNER_TEMP/exact-$pr"
git worktree add -q --detach "$work" "$pin"
cd "$work"
git diff --check "$base" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-race -trimpath '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
if [ "$PART" -eq 1 ]; then
  go test "${race[@]}" ./internal/parser/languages ./internal/resolver -run "^Test.*($focus)" -count=1 -timeout 40m -v
fi
if [ "$PART" -eq 2 ] || [ "$PART" -eq 3 ]; then
  for shard in 1 2; do
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run "^Test.*($focus)" -count=1 -timeout 45m -v
  done
fi
if [ "$PART" -eq 2 ] || [ "$PART" -eq 4 ]; then
  go vet "${packages[@]}"
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
  lint="$(go env GOPATH)/bin/golangci-lint"
  "$lint" version | grep -E 'version 2\.14\.0( |$)'
  "$lint" run --allow-parallel-runners "${packages[@]}"
fi
printf 'RESULT exact tests PR %s at %s part %s\n' "$pr" "$pin" "$PART"
