#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
main=5229fe292a31c25e694decf83f4da476fd2c3b33
share=f231f8d2ce13eb8cff52d073f3c302fd51a49714
release=618929fb7f33b1ddd976281ada2fe757ac535b0e
git fetch -q origin +refs/pull/2645/head:refs/remotes/pr/2645 +refs/pull/2656/head:refs/remotes/pr/2656
test "$(git rev-parse refs/remotes/pr/2645)" = "$share"
test "$(git rev-parse refs/remotes/pr/2656)" = "$release"
root="$RUNNER_TEMP/ref-payload-current"
start=$main
git worktree add -q --detach "$root" "$start"
cd "$root"
base=$(git merge-base HEAD "$main")
if [ "$start" = "$main" ]; then
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$share"
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit -X ours "$release"
  git merge-base --is-ancestor "$share" HEAD
  git merge-base --is-ancestor "$release" HEAD
  test "$(git rev-parse HEAD^{tree})" = 5668bd6edd4a14478e069921ee5a975f4f2c17ca
fi
printf 'BASE %s HEAD %s TREE %s\n' "$base" "$(git rev-parse HEAD)" "$(git rev-parse 'HEAD^{tree}')"
git diff --check "$base" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go test "${race[@]}" -count=1 -timeout 50m ./internal/graphview/...
    go test "${race[@]}" -count=1 -timeout 50m -v -run 'Test.*(DedicatedRelease|DedicatedBaseRelease|DedicatedChainRetirement|RefView|RefPayload|Schema|Upgrade|Migration|PayloadBuildFlight|StoredCopies)' ./internal/graph/store_sqlite
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/graph/store_sqlite/... ./internal/graphview/... ./internal/indexer/... ./internal/mcp/...
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -count=1 -timeout 50m -v -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" -run 'Test.*(DedicatedRelease|DedicatedBaseRelease|DedicatedChainRetirement|RefView|RefPayload|StoredCopies|BareOwnerTransfer|InitialBasePublisher|WalkSource)' ./internal/indexer
    go test "${race[@]}" -count=1 -timeout 50m -v -tags "gortex_mcp_sharded,gortex_mcp_shard$shard" -run 'Test.*(DedicatedRelease|DedicatedBaseRelease|RefView|RefPayload|StoredCopies)' ./internal/mcp
    go vet ./internal/graph/store_sqlite/... ./internal/graphview/... ./internal/indexer/... ./internal/mcp/...
    ;;
esac
