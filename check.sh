#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pin=71d3521cf2193228b65047f5024378f19bb3c4a5
git fetch -q https://github.com/iaghp/gortex.git +refs/heads/rebuild-and-save-race-with-3732:refs/remotes/author/interaction
test "$(git rev-parse refs/remotes/author/interaction)" = "$pin"
test "$(git show -s --format=%P "$pin")" = 'd344105484efab8d521f345600006f319ca03348 dc410336d07149c3736b8431e70f66b2a91fccf1'
git worktree add -q --detach "$RUNNER_TEMP/interaction" "$pin"
cd "$RUNNER_TEMP/interaction"
git diff --check 9b34505bd31df60cee09075f279316e9e8cafcda HEAD
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
go test "${race[@]}" ./cmd/gortex -run '^Test(StartupReadsAChangedCallWhileTheLibraryIsRebuilt|RebuildKeepsLinksFromOtherRepositories)$' -count=2 -timeout 20m -v
go test "${race[@]}" ./internal/indexer -run '^Test(ParkRepoIncoming_TakesTheStoredCall|ReplacedRepositoryTakesLinksOfAConcurrentSave)$' -count=2 -timeout 20m -v
printf 'RESULT startup and value-flow combined controls %s\n' "$pin"
