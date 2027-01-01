#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pr=3724
base=e1f63ca0a838efb87492e85659c3ad9c10ac4234
pin=6171dbb06e76b848ee2c3e203fa757b98fff9432
git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pr/$pr"
test "$(git rev-parse "refs/remotes/pr/$pr")" = "$pin"
work="$RUNNER_TEMP/exact-$pr"
git worktree add -q --detach "$work" "$pin"
cd "$work"
base=$(git merge-base "$base" HEAD)
git diff --check "$base" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" HEAD -- '*.go')
printf "Changed Go files: %s\n" "${#gofiles[@]}"
test "${#gofiles[@]}" = 16
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false')
focus='^Test.*(GoBinding|AGoBindingEditMovesCallersOfANestedModule|GoPackageOwnership|GoImport|GoWorkspace|GoWork|GoBuild|GoModule|GoReplace|MethodsBelow|AnotherMethodBelow|LayerMethod|ReboundImport|ResolutionVersion|ResolutionSemanticsVersion)'
case "$PART" in
  1)
    go test "${race[@]}" ./internal/resolver -run "$focus" -count=1 -timeout 35m -v
    go vet ./internal/indexer/... ./internal/resolver/... ./internal/semantic/goanalysis/...
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/indexer/... ./internal/resolver/... ./internal/semantic/goanalysis/...
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run "$focus" -count=1 -timeout 40m -v
    ;;
  *) exit 2;;
esac
printf 'RESULT exact tests PR %s at %s part %s\n' "$pr" "$pin" "$PART"
