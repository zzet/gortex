#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
number=3738
pin=02a729a24a9388f42428650d7beaf798efc33294
base=9b34505bd31df60cee09075f279316e9e8cafcda
git fetch -q origin "+refs/pull/$number/head:refs/remotes/pr/$number"
test "$(git rev-parse "refs/remotes/pr/$number")" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact-$number" "$pin"
cd "$RUNNER_TEMP/exact-$number"
mb=$(git merge-base "$base" HEAD)
git diff --check "$mb" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$mb" HEAD -- '*.go')
test "${#gofiles[@]}" = 6
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
focus='^Test.*(Stop|Catchup|MasterResolve|WriteRefused|PendingResolution|ResolveAll|Watcher.*Context|CurrentMutationIndexer)'
case "$PART" in
  1|2) go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$PART" ./internal/indexer -run "$focus" -count=1 -timeout 45m -v ;;
  3)
    go vet ./internal/indexer/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/indexer/...
    ;;
  *) exit 2;;
esac
printf 'RESULT exact watcher stop context %s part %s\n' "$pin" "$PART"
