#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=6078d189758823ad2288b4295e0da2d58380628e
pin=33d67f7bccfe83c65471ed96d6d1dd7e7c531715
git fetch -q origin +refs/pull/3701/head:refs/remotes/pinned/3701
test "$(git rev-parse refs/remotes/pinned/3701)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go test "${race[@]}" ./internal/parser/languages ./internal/resolver ./internal/semantic/goanalysis ./internal/graph -run '^Test.*(GoField|FieldRead|SameLine|AmbiguousField|Usage|ResolverVersion)' -count=1 -timeout 45m
    ;;
  2|3)
    shard=$((PART-1))
    go test "${race[@]}" -tags "gortex_indexer_sharded,gortex_indexer_shard$shard" ./internal/indexer -run '^Test.*(GoField|FieldRead|SameLine|AmbiguousField|CapabilityWrite|DetachedDataflow|PerSaveRestore|StaleLangsDetection)' -count=1 -timeout 45m
    ;;
  4)
    pkg=(./internal/parser/languages/... ./internal/resolver/... ./internal/semantic/goanalysis/... ./internal/graph/... ./internal/indexer/...)
    go vet "${pkg[@]}"
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners "${pkg[@]}"
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact Go field-read check %s part %s\n' "$pin" "$PART"
