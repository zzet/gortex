#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=9b34505bd31df60cee09075f279316e9e8cafcda
pin=544008c15ac46802c756ba0c1f891b539da529fa
git fetch -q origin +refs/pull/3658/head:refs/remotes/pinned/3658
test "$(git rev-parse refs/remotes/pinned/3658)" = "$pin"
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
    go test "${race[@]}" ./internal/hooks/... ./internal/agents/claudecode/... -count=1 -timeout 35m
    go test "${race[@]}" ./internal/hooks -run 'Test.*(Subagent|Briefing)' -count=6 -timeout 25m
    ;;
  2)
    go test "${race[@]}" ./cmd/gortex -run '^Test(AgentsRender|InitHooksOnly|InitAgentsFilter)' -count=1 -timeout 45m
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./internal/hooks/... ./internal/agents/claudecode/... ./cmd/gortex/...
    ;;
  *) exit 2;;
esac
printf 'RESULT exact session briefing %s part %s\n' "$pin" "$PART"
