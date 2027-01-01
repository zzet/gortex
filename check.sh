#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=6078d189758823ad2288b4295e0da2d58380628e
head=1d2a035667b2d11cc6898265879f5152bfda7f79
git fetch -q origin +refs/pull/3595/head:refs/remotes/pr/3595
test "$(git rev-parse refs/remotes/pr/3595)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
mb=$(git merge-base "$base" HEAD)
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
packages=(./internal/graph ./internal/parser/languages ./internal/resolver ./internal/query)
case "$PART" in
  1|2)
    tags="gortex_indexer_sharded,gortex_indexer_shard$PART"
    go vet -tags "$tags" ./internal/indexer
    go test "${race[@]}" -tags "$tags" ./internal/indexer -run 'Test.*(Erlang|Lua|ExtractorVersion|StaleLangsDetection|IncrementalResolver|SupportsRemote|DocumentRelink|RelinkDocument|SaveRelinksOnlyDocumentMentions).*' -count=1 -timeout 45m -v ;;
  3)
    go vet "${packages[@]}"
    go test "${race[@]}" "${packages[@]}" -count=1 -timeout 45m ;;
  4)
    git diff --check "$mb" HEAD
    mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$mb" HEAD -- '*.go')
    test "${#gofiles[@]}" -gt 0
    unformatted=$(gofmt -l "${gofiles[@]}")
    if [[ -n "$unformatted" ]]; then printf 'gofmt required:\n%s\n' "$unformatted"; exit 1; fi
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners "${packages[@]}" ./internal/indexer/ ;;
  5|6)
    shard=$((PART-4))
    tags="gortex_mcp_sharded,gortex_mcp_shard$shard"
    go vet -tags "$tags" ./internal/mcp
    go test "${race[@]}" -tags "$tags" ./internal/mcp -run 'Test.*(Analyze|Relations|Usage|Watcher|IndexRepository).*' -count=1 -timeout 45m -v ;;
  *) exit 2 ;;
esac
printf 'RESULT exact Erlang declaration relinking %s part %s\n' "$head" "$PART"
