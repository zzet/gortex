#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pin=1dfdc34b5bc75979db8eb72a65e1a29df09029f8
base=47a3e215ef476970044c4f9fc10d11c3fbc6d7c7
git fetch -q origin +refs/pull/3759/head:refs/remotes/pinned/3759
test "$(git rev-parse refs/remotes/pinned/3759)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1|2)
    tags="gortex_mcp_sharded,gortex_mcp_shard$PART"
    go test "${race[@]}" -tags "$tags" ./internal/mcp -run 'Test.*(Detect|RelationFreshness|Publication|MutationReceipt|FreshnessReceipt|GraphReadback|BatchTransaction|Republish|ViewFreshness)' -count=1 -timeout 45m
    ;;
  3)
    go vet ./internal/mcp
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/mcp/...
    ;;
  4)
    go test -trimpath ./internal/mcp -run '^$' -bench '^BenchmarkChangeImpactFiles$' -benchtime=350ms -count=5 -timeout 40m
    ;;
  *) exit 2;;
esac
printf 'RESULT exact detection publication evidence %s part %s\n' "$pin" "$PART"
