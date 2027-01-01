#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
previous=d78285e30ac830085dd1188ab01e0b12199bbbec
head=4b3a074da3a059f0be4c7a6a6d5ced182ac5f378
git fetch -q origin +refs/pull/3707/head:refs/remotes/pr/3707
test "$(git rev-parse refs/remotes/pr/3707)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$head"
cd "$RUNNER_TEMP/exact"
test "$(git diff --name-only "$previous" HEAD)" = internal/parser/tsalias/generated_config_test.go
git diff --check "$previous" HEAD
test -z "$(gofmt -l internal/parser/tsalias/generated_config_test.go)"
go vet ./internal/parser/tsalias
go test -trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false ./internal/parser/tsalias -count=1 -v
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
lint="$(go env GOPATH)/bin/golangci-lint"
"$lint" version | grep -E 'version 2\.14\.0( |$)'
"$lint" run --allow-parallel-runners ./internal/parser/tsalias
printf 'RESULT exact test-only tsalias revision %s passed\n' "$head"
