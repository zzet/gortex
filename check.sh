#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
number=3640
head=0e27560dca4876baee71d9ca5315b528ce9c51f5
git fetch -q origin "+refs/pull/$number/head:refs/remotes/pr/$number"
test "$(git rev-parse "refs/remotes/pr/$number")" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
base=6078d189758823ad2288b4295e0da2d58380628e
test "$(git merge-base HEAD "$base")" = "$base"
git diff --check "$base" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
unformatted=$(gofmt -l "${gofiles[@]}")
test -z "$unformatted" || { printf '%s\n' "$unformatted"; exit 1; }
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
check_index() {
  local pattern=$1
  shift
  for shard in shard1 shard2; do
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_$shard" ./internal/indexer -run "$pattern" -count=1 -timeout 45m -v
  done
  go vet ./internal/indexer/... ./internal/resolver/... "$@"
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
  "$(go env GOPATH)/bin/golangci-lint" version | grep -E 'version 2\.14\.0( |$)'
  "$(go env GOPATH)/bin/golangci-lint" run --allow-parallel-runners ./internal/indexer/... ./internal/resolver/... "$@"
}
case "$PART" in
  1) go test "${race[@]}" ./internal/parser/languages ./internal/parser/forest ./internal/resolver/... ./internal/graph/... -count=1 -timeout 50m ;;
  2) check_index 'TestPathInclude|TestCallsFollowTheIncludedFile|TestMemberCallsGoByTheDeclaredClass|TestImportPlacement|TestCppCallsOfOneNameOnALineAfterALaterIndexMatchAFreshIndex|TestContractLanguageVersions|TestExtractorVersion|TestStaleLangsDetection' ./internal/parser/languages/... ./internal/parser/forest/... ;;
  *) exit 2 ;;
esac
