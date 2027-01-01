#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pin=4c2917e3693bea3eef5b96332089f547b5a52ec4
base=6078d189758823ad2288b4295e0da2d58380628e
git fetch -q origin +refs/pull/3712/head:refs/remotes/pinned/3712
test "$(git rev-parse refs/remotes/pinned/3712)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
packages=(./internal/graph ./internal/graph/store_sqlite ./internal/indexer ./internal/mcp ./internal/resolver)
test "$PART" -ge 1 && test "$PART" -le "${#packages[@]}"
export GOMAXPROCS=2 GOGC=50 GOMEMLIMIT=6GiB
package=${packages[PART-1]}
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
lint="$(go env GOPATH)/bin/golangci-lint"
"$lint" version | grep -E 'version 2\.14\.0( |$)'
/usr/bin/time -v "$lint" run --concurrency 2 --allow-parallel-runners --timeout 28m "$package"
printf 'RESULT exact Linux lint %s\n' "$pin"
