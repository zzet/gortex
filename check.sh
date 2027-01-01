#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
pin=066f08200c9c535f3fafbb81a408062de70e6db7
base=6078d189758823ad2288b4295e0da2d58380628e
git fetch -q origin +refs/pull/3744/head:refs/remotes/pinned/3744
test "$(git rev-parse refs/remotes/pinned/3744)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" = 2
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
tags="gortex_mcp_sharded,gortex_mcp_shard$PART"
go test "${race[@]}" -tags "$tags" ./internal/mcp -run 'Test.*(CompactToolsList|Facade.*Schema|FacadePublic|FacadeCapability|FacadeDiscovery|ChangeDetect|ReviewFacade)' -count=1 -timeout 40m -v
if [ "$PART" = 2 ]; then
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
  lint="$(go env GOPATH)/bin/golangci-lint"
  "$lint" version | grep -E 'version 2\.14\.0( |$)'
  "$lint" run --allow-parallel-runners ./internal/mcp/...
fi
printf 'RESULT exact compact source and options schema %s part %s\n' "$pin" "$PART"
