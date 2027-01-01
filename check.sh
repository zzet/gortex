#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=6078d189758823ad2288b4295e0da2d58380628e
pin=544008c15ac46802c756ba0c1f891b539da529fa
git fetch -q origin +refs/pull/3658/head:refs/remotes/pinned/3658
test "$(git rev-parse refs/remotes/pinned/3658)" = "$pin"
case "$PART" in
  1) commit=$(git merge-base "$base" "$pin");;
  2) commit=$pin;;
  *) exit 2;;
esac
git worktree add -q --detach "$RUNNER_TEMP/exact" "$commit"
cd "$RUNNER_TEMP/exact"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
export GORTEX_HOOK_SESSION_DIR="$RUNNER_TEMP/warm-sessions"
mkdir -p "$GORTEX_HOOK_SESSION_DIR"
go test "${race[@]}" ./internal/hooks -run '^TestRunCodexStopBriefingMatchesCodexStopSchema$' -count=1 -timeout 15m
set +e
go test "${race[@]}" ./internal/hooks -run '^TestRunCodexStopBriefingMatchesCodexStopSchema$' -count=1 -timeout 15m
echo "WARM EXIT $?"
set -e
for run in 1 2 3; do
  export GORTEX_HOOK_SESSION_DIR="$RUNNER_TEMP/clean-sessions-$run"
  mkdir -p "$GORTEX_HOOK_SESSION_DIR"
  go test "${race[@]}" ./internal/hooks -run 'Test.*(Subagent|Briefing)' -count=1 -timeout 15m
done
printf 'RESULT isolated hook session cases %s part %s\n' "$commit" "$PART"
