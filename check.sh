#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=6078d189758823ad2288b4295e0da2d58380628e
pin=67e7257089f4c72d78d3b290909044abf6dce56d
git fetch -q origin +refs/pull/3747/head:refs/remotes/pr/3747
test "$(git rev-parse refs/remotes/pr/3747)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" "$pin")
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go test "${race[@]}" ./internal/graph ./cmd/gortex -run 'Test.*(Startup|Rebuild|Restore|Replaced|ParkRepo|EdgeKey|Layer)' -count=1 -timeout 45m
    go test "${race[@]}" ./internal/graph/store_sqlite -run 'Test.*(Reindex|ReplaceFiles|Evict|Shadow|ChainFold|EnrichmentResume|EdgeTextCache)' -count=1 -timeout 45m
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run 'Test.*(ParkRepoIncoming|ReplacedRepository|RepoReplace|Rebuild|Reindex|DeletionImporter|ManifestInert|ReindexIncremental)' -count=1 -timeout 45m
    ;;
  4)
    go vet ./cmd/gortex/... ./internal/graph/... ./internal/indexer/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./cmd/gortex/... ./internal/graph/... ./internal/indexer/...
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact startup library recovery %s phase %s\n' "$pin" "$PART"
