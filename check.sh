#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=5229fe292a31c25e694decf83f4da476fd2c3b33
head=91bc213f63a8f1f9539f5f113900d541d854aef6
git fetch -q origin +refs/pull/3707/head:refs/remotes/pr/3707
test "$(git rev-parse refs/remotes/pr/3707)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
mb=$(git merge-base "$base" HEAD)
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1|2)
    tags="gortex_indexer_sharded,gortex_indexer_shard$PART"
    go vet -tags "$tags" ./internal/indexer
    go test "${race[@]}" -tags "$tags" ./internal/indexer -run 'Test.*(Generated|Alias|Nuxt|SideChannel|DependencyRevisionConfig|ConfigHash|CommitLayer|RefView).*' -count=1 -timeout 45m -v ;;
  3)
    packages=(./internal/parser/tsalias ./internal/parser/nuxtimports ./internal/indexer/source)
    go vet "${packages[@]}"
    go test "${race[@]}" "${packages[@]}" -count=1 -timeout 25m ;;
  4)
    git diff --check "$mb" HEAD
    mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$mb" HEAD -- '*.go')
    test "${#gofiles[@]}" -gt 0
    unformatted=$(gofmt -l "${gofiles[@]}")
    if [[ -n "$unformatted" ]]; then printf 'gofmt required:\n%s\n' "$unformatted"; exit 1; fi
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/parser/tsalias ./internal/parser/nuxtimports ./internal/indexer/source ./internal/indexer/ ;;
  *) exit 2 ;;
esac
printf 'RESULT generated alias revision %s part %s\n' "$head" "$PART"
