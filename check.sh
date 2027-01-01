#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
main=6078d189758823ad2288b4295e0da2d58380628e
pr=3739
head=e957983220a0b6e14ec5c2af319b84f969b7fced
focus='^Test.*(Rust|RsExtractor)'
pkgs=(./internal/resolver ./internal/parser/languages)
lintpkgs=(./internal/resolver/... ./internal/parser/languages)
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
case "$PART" in
  2)
    for shard in 1 2; do
      go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run "$focus" -count=1 -timeout 50m
    done
    ;;
  1)
    go test "${race[@]}" "${pkgs[@]}" -run "$focus" -count=1 -timeout 50m
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners "${lintpkgs[@]}"
    ;;
esac
printf 'RESULT exact contributor #%s %s phase %s\n' "$pr" "$head" "$PART"
