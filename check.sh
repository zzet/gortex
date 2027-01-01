#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=5229fe292a31c25e694decf83f4da476fd2c3b33
head=e30720b58e08f76efa44a5f37cd14f537b9eeab8
git fetch -q origin +refs/pull/3706/head:refs/remotes/pr/3706
test "$(git rev-parse refs/remotes/pr/3706)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
mb=$(git merge-base "$base" HEAD)
git diff --check "$mb" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$mb" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
packages=(./internal/parser/languages ./internal/graph ./internal/resolver ./internal/semantic ./internal/semantic/goanalysis)
case "$PART" in
  1|2)
    names=$(git diff --function-context "$mb" "$head" -- 'internal/indexer/*_test.go' | awk '/^[ +]func Test[[:alnum:]_]+\(/ {sub(/^[ +]func /,""); sub(/\(.*/,""); print}' | sort -u | paste -sd '|' -)
    test -n "$names"
    tags="gortex_indexer_sharded,gortex_indexer_shard$PART"
    go vet -tags "$tags" ./internal/indexer
    go test "${race[@]}" -tags "$tags" ./internal/indexer -run "^($names|TestExtractorVersion.*|TestStaleLangsDetection|Test.*(ArgOf|Argument|CrossRepositoryCalls).*)$" -count=1 -timeout 45m -v ;;
  3)
    go vet "${packages[@]}"
    go test "${race[@]}" "${packages[@]}" -count=1 -timeout 50m ;;
  4)
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners "${packages[@]}" ./internal/indexer/ ;;
  *) exit 2 ;;
esac
printf 'RESULT exact Go argument-link revision %s part %s\n' "$head" "$PART"
