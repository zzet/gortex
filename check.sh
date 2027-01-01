#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
main=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=e4ce4c620e74826bac2e91265dec6d647b4a348e
git fetch -q origin +refs/pull/3712/head:refs/remotes/pr/3712
test "$(git rev-parse refs/remotes/pr/3712)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/foreign-exact" "$pin"
cd "$RUNNER_TEMP/foreign-exact"
base=$(git merge-base "$main" HEAD)
git diff --check "$base" HEAD
git diff --name-only -z --diff-filter=ACMRT "$base" HEAD -- '*.go' | xargs -0 gofmt -l > "$RUNNER_TEMP/formatted.txt"
if test -s "$RUNNER_TEMP/formatted.txt"; then cat "$RUNNER_TEMP/formatted.txt"; exit 1; fi
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go vet ./internal/graph ./internal/resolver
    go test "${race[@]}" ./internal/graph ./internal/resolver -count=1 -timeout 45m
    go test "${race[@]}" ./internal/graph/store_sqlite -run 'Test.*(Folder|FileIdentity|Projection|Capabilities|Generation|PreparedResolver)' -count=1 -timeout 45m ;;
  2|3)
    shard=$((PART-1))
    tags="gortex_indexer_sharded,gortex_indexer_shard$shard"
    go vet -tags "$tags" ./internal/indexer
    go test "${race[@]}" -tags "$tags" ./internal/indexer -run 'Test.*(Foreign|CrossRepository|AmbiguousCall|ExtractorVersion|Capability|SaveKeeps|SaveRestores|CrossWorkspace).*' -count=1 -timeout 45m -v ;;
  4)
    for shard in 1 2; do
      tags="gortex_mcp_sharded,gortex_mcp_shard$shard"
      go vet -tags "$tags" ./internal/mcp
      go test "${race[@]}" -tags "$tags" ./internal/mcp -run 'Test.*(ContractCoreCapability|CrossRepository|CrossWorkspace).*' -count=1 -timeout 45m -v
    done ;;
  5)
    bin="$RUNNER_TEMP/lint"
    mkdir -p "$bin"
    curl -fsSL --retry 2 https://github.com/golangci/golangci-lint/releases/download/v2.14.0/golangci-lint-2.14.0-linux-amd64.tar.gz | tar -xz --strip-components=1 -C "$bin"
    "$bin/golangci-lint" version | grep -E 'version 2\.14\.0( |$)'
    "$bin/golangci-lint" run --allow-parallel-runners ./internal/graph/... ./internal/indexer/... ./internal/resolver/... ./internal/mcp/... ;;
  *) exit 2 ;;
esac
