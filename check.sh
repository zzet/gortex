#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=9b34505bd31df60cee09075f279316e9e8cafcda
head=512e4cbdb978301cc30c49189102cdf36957e505
git fetch -q origin +refs/pull/3728/head:refs/remotes/pr/3728
test "$(git rev-parse refs/remotes/pr/3728)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
mb=$(git merge-base "$base" HEAD)
git diff --check "$mb" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$mb" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go vet ./internal/parser/languages ./internal/semantic/goanalysis
    go test "${race[@]}" ./internal/parser/languages -count=1 -timeout 45m
    ;;
  2)
    for shard in 1 2; do
      go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run 'Test.*(Go.*(Usage|Initializer|FunctionValue|Package|Argument|Bare)|ExtractorVersion|StaleLangsDetection|WatcherSemantic|ReboundGo|RestoredGoUses)' -count=1 -timeout 45m
    done
    go test "${race[@]}" -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^Test(RefreshRestoredGoUsesUnderDefaultWatch|IndexFile_DefaultWatchRefreshesRestoredGoUses|MultiWatcher_DefaultWatchRefreshesRestoredGoUses)$' -count=1 -timeout 15m -v
    ;;
  3)
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/parser/languages ./internal/indexer/... ./internal/semantic/goanalysis/... ./internal/resolver/...
    ;;
  4)
    go test "${race[@]}" ./internal/semantic ./internal/semantic/goanalysis -count=1 -timeout 45m
    ;;
  5)
    go test "${race[@]}" ./internal/resolver -run '^Test.*(SemanticReadKind|MethodValuePromotesReadToReferences|BareFunctionValue|FormerTarget|RestoredFiles|ResolveViaLSP)' -count=1 -timeout 45m
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact package initializer usage %s part %s\n' "$head" "$PART"
