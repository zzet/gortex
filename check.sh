#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
main=6078d189758823ad2288b4295e0da2d58380628e
head=3ea08659a8afe49cb62fad93a65d95d2bfb4cc43
git fetch -q origin +refs/pull/3591/head:refs/remotes/pr/3591
test "$(git rev-parse refs/remotes/pr/3591)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$main" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
focus='^Test.*(Receiver|MemberCall|PackageFunction|SameLine|Placeholder|IncrementalShape|Rust.*Call|Python.*Call|Go.*Arg|ResolverVersion)'
case "$PART" in
  1)
    go test "${race[@]}" ./internal/graph ./internal/resolver ./internal/parser/languages -run "$focus" -count=1 -timeout 45m
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run "$focus" -count=1 -timeout 45m
    ;;
  4)
    go vet ./internal/graph/... ./internal/parser/... ./internal/indexer/... ./internal/resolver/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/graph/... ./internal/parser/... ./internal/indexer/... ./internal/resolver/...
    ;;
  *) exit 2;;
esac
printf 'RESULT exact co-receiver review %s part %s\n' "$head" "$PART"
