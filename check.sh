#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
before=23b149439daa8a86cab974aa236ba412a83942d8
pin=a0bb254d7c9d0e39df8b9d315f0c51beeec0f83c
git fetch -q origin +refs/pull/3481/head:refs/remotes/pr/3481
test "$(git rev-parse refs/remotes/pr/3481)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
expected=$'internal/graph/store_sqlite/receiver_mutation_batch_test.go\ninternal/graph/store_sqlite/store_generation_read_test.go'
test "$(git diff --name-only "$before" HEAD)" = "$expected"
git diff --check "$before" HEAD
git diff --name-only -z "$before" HEAD -- '*.go' | xargs -0 gofmt -l > "$RUNNER_TEMP/format.txt"
test ! -s "$RUNNER_TEMP/format.txt"
go vet ./internal/graph/store_sqlite
go test -trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false \
  ./internal/graph/store_sqlite -run '^Test(GenerationCapabilityChecklistIsComplete|GenerationReadIsolation|ReceiverMutation.*)$' -count=1 -v | tee "$RUNNER_TEMP/test.log"
grep -q '^--- PASS: TestReceiverMutationReaderIsolatesGenerations' "$RUNNER_TEMP/test.log"
grep -q '^--- PASS: TestGenerationCapabilityChecklistIsComplete' "$RUNNER_TEMP/test.log"
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
lint="$(go env GOPATH)/bin/golangci-lint"
"$lint" version | grep -E 'version 2\.14\.0( |$)'
"$lint" run --allow-parallel-runners ./internal/graph/store_sqlite
