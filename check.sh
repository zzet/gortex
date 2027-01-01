#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=762686dd344ec248f06546aeeab5f922c3042d95
head=b3ef1f092a371cbb47b613cc1daa6095ff0c3e63
git fetch -q origin +refs/pull/3729/head:refs/remotes/pr/3729
test "$(git rev-parse refs/remotes/pr/3729)" = "$head"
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
    go vet ./internal/resolver/... ./internal/semantic/...
    go test "${race[@]}" ./internal/resolver/... ./internal/semantic/... -count=1 -timeout 45m
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run 'Test.*(Java|Gson|OverrideDispatch|IncrementalAttribution|SemanticIncremental|ScopedConfirmation)' -count=1 -timeout 45m
    ;;
  4)
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/resolver/... ./internal/semantic/... ./internal/indexer/...
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact Java scoped override %s part %s\n' "$head" "$PART"
