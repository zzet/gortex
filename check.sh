#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=9b34505bd31df60cee09075f279316e9e8cafcda
head=33cc82b90f2c7ef0e11932bc6a40ddcce48e0e46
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
    go test "${race[@]}" ./internal/semantic ./internal/semantic/goanalysis -count=1 -timeout 45m
    ;;
  2)
    go test "${race[@]}" ./internal/resolver -run '^Test.*(SemanticReadKind|MethodValuePromotesReadToReferences|BareFunctionValue|FormerTarget|RestoredFiles|ResolveViaLSP)' -count=1 -timeout 45m
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact package initializer usage %s part %s\n' "$head" "$PART"
