#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=9d91a7adf35118872ff21bcab53ddddbec48410f
head=6bec672ed0871cd1860fbbe9d2431b40610a1d59
git fetch -q origin +refs/pull/3751/head:refs/remotes/pr/3751
test "$(git rev-parse refs/remotes/pr/3751)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
mb=$(git merge-base "$base" HEAD)
git diff --check "$mb" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$mb" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go test "${race[@]}" ./internal/parser/languages -count=1 -timeout 45m
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run '^Test.*(GoStdlib|Go.*Receiver|GoLocal|Go.*Parameter|ExtractorVersion)' -count=1 -timeout 45m
    ;;
  4)
    go vet ./internal/parser/languages ./internal/indexer ./internal/resolver
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --concurrency 2 --allow-parallel-runners ./internal/parser/languages ./internal/indexer ./internal/resolver
    ;;
  5)
    go test "${race[@]}" ./internal/resolver -count=1 -timeout 45m
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact Go parameter types %s part %s\n' "$head" "$PART"
