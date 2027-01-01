#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=6078d189758823ad2288b4295e0da2d58380628e
pin=c011852a71c023a64b7ecac4284f5c77ac51b51b
git fetch -q origin +refs/pull/3750/head:refs/remotes/pinned/3750
test "$(git rev-parse refs/remotes/pinned/3750)" = "$pin"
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
    go test "${race[@]}" -tags "gortex_mcp_sharded,gortex_mcp_shard$PART" ./internal/mcp -run '^Test.*(TestTargets?|ChangeTests|ChangeSession|RustTest|Compact.*Schema)' -count=1 -timeout 45m
    ;;
  3)
    go test "${race[@]}" ./internal/graph -count=1 -timeout 45m
    go test "${race[@]}" ./internal/graph/store_sqlite -run '^Test.*(ReadImpactEdges|BFSAdmission)' -count=1 -timeout 35m
    ;;
  4|5|6)
    packages=(./internal/graph ./internal/graph/store_sqlite ./internal/mcp)
    package=${packages[PART-4]}
    export GOMAXPROCS=2 GOGC=50 GOMEMLIMIT=6GiB
    go vet "$package"
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --concurrency 2 --allow-parallel-runners --timeout 28m "$package"
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact test target batch %s part %s\n' "$pin" "$PART"
