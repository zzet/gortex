#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pin=18218a6da410e74dfb2e55a44632fce259e338fa
base=9b34505bd31df60cee09075f279316e9e8cafcda
git fetch -q origin +refs/pull/3742/head:refs/remotes/pinned/3742
test "$(git rev-parse refs/remotes/pinned/3742)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1|2)
    tags="gortex_mcp_sharded,gortex_mcp_shard$PART"
    go test "${race[@]}" -tags "$tags" ./internal/mcp -run 'Test.*(ChangeImpact|ImpactFiles|GCX|TOON|ChangeGuard|Facade.*Schema|ViewFreshness|ResponseBudget)' -count=1 -timeout 45m
    ;;
  3)
    go test "${race[@]}" ./internal/{analysis,graph,reach} -count=1 -timeout 45m
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/analysis/... ./internal/graph/... ./internal/reach/... ./internal/mcp/...
    ;;
  4)
    go test -trimpath ./internal/mcp -run '^$' -bench '^BenchmarkChangeImpactFiles$' -benchtime=350ms -count=5 -timeout 40m
    ;;
  *) exit 2;;
esac
printf 'RESULT exact change.impact files %s part %s\n' "$pin" "$PART"
