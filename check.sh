#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=47a3e215ef476970044c4f9fc10d11c3fbc6d7c7
head=aa93fe4e7bb84bb9240d12136900caa776449b58
git fetch -q origin +refs/pull/3758/head:refs/remotes/pinned/3758
test "$(git rev-parse refs/remotes/pinned/3758)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" "$head")
git diff --check "$anchor" HEAD
mapfile -d '' -t changed < <(git diff --name-only --diff-filter=ACM -z "$anchor" HEAD -- '*.go')
test "${#changed[@]}" = 2
test -z "$(gofmt -l "${changed[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go test "${race[@]}" ./internal/graph -count=1 -timeout 45m
    go test "${race[@]}" ./internal/{graph/store_sqlite,resolver} -run 'Test.*(FnValue|Callback|Placeholder|Repoint)' -count=1 -timeout 40m -v
    ;;
  2)
    go test "${race[@]}" ./cmd/gortex -run '^TestRebuildKeepsLinksFromOtherRepositories$' -count=2 -timeout 30m -v
    go test "${race[@]}" ./cmd/gortex -count=1 -timeout 45m
    ;;
  3)
    go vet ./internal/graph ./cmd/gortex
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --concurrency 2 --allow-parallel-runners ./internal/graph ./cmd/gortex
    ;;
  *) exit 2;;
esac
printf 'RESULT exact same-name field read %s part %s\n' "$head" "$PART"
