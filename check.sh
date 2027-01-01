#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
head=c72a0a40c324224660e09672f9520df9c764514d
base=a3932c91ef162af746d79add4e4d28024e7fd89f
git fetch -q origin +refs/pull/3715/head:refs/remotes/pr/3715
test "$(git rev-parse refs/remotes/pr/3715)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
git diff --check "$base" "$head"
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1|2)
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$PART" ./internal/indexer -run '^Test(ContractCore(SelectedBackend|Empty|FullRoot|SparseNamespace|InstalledClaimed|FullNamespace)|ClaimedAsyncBaseCopies|ClaimedDedicatedBaseReparsesInterruptedContractNamespace|RefView(OverPublishedBase|BuildsOnce|SelectionIsWhat|RebuildsPayload)|ContractInputRetry)' -count=1 -timeout 42m -v
    ;;
  3)
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    go vet ./internal/indexer/...
    "$(go env GOPATH)/bin/golangci-lint" run --allow-parallel-runners ./internal/indexer/...
    ;;
  *) exit 2 ;;
esac
