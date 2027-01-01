#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=6078d189758823ad2288b4295e0da2d58380628e
pin=881667553fc45b5c9da6b448f75a56f32c5636c2
git fetch -q origin +refs/pull/3749/head:refs/remotes/pinned/3749
test "$(git rev-parse refs/remotes/pinned/3749)" = "$pin"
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
    go test "${race[@]}" -tags "gortex_mcp_sharded,gortex_mcp_shard$PART" ./internal/mcp -run '^Test.*(Detect|ChangeContract|ChangeSession|RustTest|Facade.*Guard|Compact.*Schema)' -count=1 -timeout 45m
    ;;
  3)
    go vet ./internal/mcp/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/mcp/...
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact detect include check %s part %s\n' "$pin" "$PART"
