#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
head=bb10d0e59a65b0c0d08627fabb933f09892a6be5
git fetch -q origin +refs/pull/3732/head:refs/remotes/pr/3732
test "$(git rev-parse refs/remotes/pr/3732)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
focus='^Test.*(Placeholder|Repoint|Restub|DataFlow|ValueFlow|ArgOf|Rebuild|Replace|CrossRepo|GoModule)'
case "$PART" in
  1)
    go test "${race[@]}" ./internal/graph ./internal/graph/store_sqlite ./internal/resolver -run "$focus" -count=1 -timeout 45m
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run "$focus" -count=1 -timeout 45m
    ;;
  4)
    go test "${race[@]}" ./cmd/gortex -run '^TestRebuildKeepsLinksFromOtherRepositories' -count=1 -timeout 45m -v
    ;;
  5)
    go vet ./internal/graph/... ./internal/indexer/... ./internal/resolver/... ./cmd/gortex/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/graph/... ./internal/indexer/... ./internal/resolver/... ./cmd/gortex/...
    ;;
  *) exit 2;;
esac
printf 'RESULT exact cross-repository value-flow review %s part %s\n' "$head" "$PART"
