#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
main=d0c3bbd803a23e69b0aceb4c4adc7a9a3d92764e
case "$PART" in
  1|2|3) pr=3522; head=19c899441e4a10e9c67f12e3de42100e652c6449; phase=$PART;;
  4|5|6) pr=3543; head=8be276bc657cad9ad3de757850721e210aaf0092; phase=$((PART-3));;
  *) exit 2;;
esac
git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pinned/$pr"
test "$(git rev-parse "refs/remotes/pinned/$pr")" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$main" "$head")
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
focus='^Test.*(Rust.*(Mount|Module|Cargo|Qualified|Scope|Glob|NamedField|Tuple|Dependency|Reexport|Conditional)|ResolverVersionIsPinned|StaleLangsDetection)'
case "$phase" in
  1|2)
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$phase" ./internal/indexer -run "$focus" -count=1 -timeout 45m -v
    ;;
  3)
    go test "${race[@]}" ./internal/resolver ./internal/parser/languages -run "$focus" -count=1 -timeout 45m -v
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/resolver/... ./internal/parser/... ./internal/indexer/...
    ;;
esac
printf 'RESULT Rust contributor %s %s phase %s\n' "$pr" "$head" "$phase"
