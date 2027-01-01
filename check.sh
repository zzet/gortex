#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=6078d189758823ad2288b4295e0da2d58380628e
pin=dd916bbb0c44280cbf243e7561781bdb97b37c65
git fetch -q origin +refs/pull/3746/head:refs/remotes/pinned/3746
test "$(git rev-parse refs/remotes/pinned/3746)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" = 2
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1|2)
    tags="gortex_indexer_sharded,gortex_indexer_shard$PART"
    go test "${race[@]}" -tags "$tags" ./internal/indexer -run '^Test(Manifest|RawEdgeProof|ContractCore|Incremental.*Manifest|.*InertSave)' -count=1 -timeout 45m -v
    ;;
  3)
    go vet ./internal/indexer/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/indexer/...
    ;;
  *) exit 2;;
esac
printf 'RESULT exact primary manifest source %s part %s\n' "$pin" "$PART"
