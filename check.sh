#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=47a3e215ef476970044c4f9fc10d11c3fbc6d7c7
head=a09a8f310f59b2e5c3a0c195ff83d1f3973a0925
git fetch -q origin +refs/pull/3756/head:refs/remotes/pinned/3756
test "$(git rev-parse refs/remotes/pinned/3756)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
mb=$(git merge-base "$base" HEAD)
git diff --check "$mb" HEAD
git diff --name-only --diff-filter=ACM -z "$mb" HEAD -- '*.go' | xargs -0 gofmt -l > "$RUNNER_TEMP/first-load-format.txt"
test ! -s "$RUNNER_TEMP/first-load-format.txt"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
if [[ "$RUNNER_OS" == Linux ]]; then
  case "$PART" in
    1) go test "${race[@]}" ./internal/graph/store_sqlite -count=1 -timeout 50m ;;
    2)
      go test "${race[@]}" ./internal/platform ./internal/serverstack -count=1 -timeout 40m
      go test "${race[@]}" ./internal/graph/store_sqlite -run '^Test.*(FirstIndex|FirstLoad|Checkpoint)' -count=3 -timeout 35m -v
      ;;
    3)
      go vet ./internal/graph/store_sqlite ./internal/platform
      go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
      lint="$(go env GOPATH)/bin/golangci-lint"
      "$lint" version | grep -E 'version 2\.14\.0( |$)'
      "$lint" run --concurrency 2 --allow-parallel-runners ./internal/graph/store_sqlite ./internal/platform
      ;;
    *) exit 2;;
  esac
else
  go vet ./internal/graph/store_sqlite ./internal/platform
  go test "${race[@]}" ./internal/platform -count=1 -timeout 25m
  go test "${race[@]}" ./internal/graph/store_sqlite -run '^Test.*(FirstIndex|FirstLoad|Checkpoint)' -count=3 -timeout 35m -v
fi
printf 'RESULT first-load store exact %s %s part %s\n' "$head" "$RUNNER_OS" "$PART"
