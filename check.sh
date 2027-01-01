#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=a3932c91ef162af746d79add4e4d28024e7fd89f
slot=$(((PART-1)%3+1))
case "$slot" in
  1) pr=3717; pin=33c8d86e094da10a10caf5549927601aa623f5d8; mcp='Guide|DedicatedFresh|ViewSelector|Schema|Legacy|ScopeGuidance' ;;
  2) pr=3718; pin=c6e4339b622093aa9167c73c4ac68dddd454cbfd; mcp='ChangeContract|DedicatedFresh|DetectDerived|IncompleteImpact|PreviewEdit|VerifyRelative|VerifyTOON|EditPlanAndTestsRelative|FreshLabel|Freshness' ;;
  3) pr=3719; pin=316e6835ae485b826ecffceec63e48b14b2a9928; mcp='FreshnessRefusal|Freshness|DedicatedFresh|Strict|WatchFallback' ;;
esac
git fetch -q origin "+refs/pull/$pr/head:refs/remotes/pr/$pr"
test "$(git rev-parse "refs/remotes/pr/$pr")" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
git diff --check "$base" "$pin"
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$base" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
if [ "$PART" -le 3 ]; then
  for shard in 1 2; do
    go test "${race[@]}" -tags "gortex_mcp_sharded,gortex_mcp_shard$shard" ./internal/mcp -run "^Test.*($mcp)" -count=1 -timeout 45m -v
  done
else
  case "$pr" in
    3717)
      go test "${race[@]}" ./internal/agents/... ./internal/profiles/... -count=1 -timeout 45m
      go test "${race[@]}" ./cmd/gortex -run 'Test.*(Guide|AgentRender|AgentInstall|Migrate|Sync|Skill)' -count=1 -timeout 30m -v
      packages=(./cmd/gortex ./internal/mcp/... ./internal/agents/... ./internal/profiles/...) ;;
    3718) packages=(./internal/mcp/...) ;;
    3719)
      go test "${race[@]}" ./cmd/gortex -run 'Test.*(CLIRequireFresh|Freshness|StatusTUI|DaemonStatus|DaemonCall|RequireExact)' -count=1 -timeout 35m -v
      packages=(./cmd/gortex ./internal/mcp/...) ;;
  esac
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
  go vet "${packages[@]}"
  "$(go env GOPATH)/bin/golangci-lint" run --allow-parallel-runners "${packages[@]}"
fi
printf 'RESULT exact freshness check PR %s head %s part %s\n' "$pr" "$pin" "$PART"
