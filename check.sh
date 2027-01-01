#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
head=ba00ae076c6a0f01e0b831f0021e9ab76bc2781c
base=a3932c91ef162af746d79add4e4d28024e7fd89f
git fetch -q origin +refs/pull/3714/head:refs/remotes/pr/3714
test "$(git rev-parse refs/remotes/pr/3714)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
git diff --check "$base" "$head"
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" "$head" -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1) go test "${race[@]}" ./internal/graph ./internal/parser/languages ./internal/resolver -count=1 -timeout 50m ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run 'Test(Kotlin|StaleLangsDetection|.*Carry.*|.*Introduced.*)' -count=1 -timeout 42m -v ;;
  4)
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    go vet ./internal/graph ./internal/parser/languages ./internal/resolver ./internal/indexer/...
    "$(go env GOPATH)/bin/golangci-lint" run --allow-parallel-runners ./internal/graph ./internal/parser/languages ./internal/resolver ./internal/indexer/...
    ;;
  *) exit 2 ;;
esac
