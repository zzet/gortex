#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
main=5229fe292a31c25e694decf83f4da476fd2c3b33
head=99abeb5c7d3fb356624ca7c0e6075ad007031d70
git fetch -q origin +refs/pull/3418/head:refs/remotes/pr/3418
test "$(git rev-parse refs/remotes/pr/3418)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
base=$(git merge-base HEAD $main)
git diff --check "$base" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1) go test "${race[@]}" ./internal/resolver ./internal/parser/languages -count=1 -timeout 50m ;;
  2)
    for shard in shard1 shard2; do
      go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_$shard" ./internal/indexer -run 'Test.*(Python|Reexport|ReExport|IncomingCarry|DeferredCarryOver|UnchangedReader|ScopedResolve|ImportDelta)' -count=1 -timeout 50m -v
    done
    go vet ./internal/indexer/... ./internal/resolver/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    "$(go env GOPATH)/bin/golangci-lint" run --allow-parallel-runners ./internal/indexer/... ./internal/resolver/...
    ;;
  *) exit 2 ;;
esac
