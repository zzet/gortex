#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=762686dd344ec248f06546aeeab5f922c3042d95
head=742a77598c98b6584094e6a5ddb91e5eb28677ca
git fetch -q origin +refs/pull/3683/head:refs/remotes/pr/3683
test "$(git rev-parse refs/remotes/pr/3683)" = "$head"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$base"
cd "$RUNNER_TEMP/exact"
git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$head"
test "$(git rev-parse HEAD^{tree})" = 4d863310f9596c8afc0514138e7dd90795de5dd2
mb=$base
git diff --check "$mb" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$mb" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
case "$PART" in
  1)
    go vet ./cmd/gortex ./internal/agents/claudecode
    go test "${race[@]}" ./cmd/gortex -run 'Test.*(Hook|Proxy|Plugin|ToolSurface|ToolPolicy)' -count=1 -timeout 45m
    go test "${race[@]}" ./internal/agents/claudecode -count=1 -timeout 45m
    ;;
  2)
    python3 -I - <<'PY'
import json
from pathlib import Path
lock=json.loads(Path('tools/claude-cli-min/package-lock.json').read_text())
assert lock['packages']['']['dependencies']=={'@anthropic-ai/claude-code':'2.1.139'}
for name, data in lock['packages'].items():
    if name:
        assert name.startswith('node_modules/@anthropic-ai/claude-code')
        assert data['version']=='2.1.139'
        assert data['resolved'].startswith('https://registry.npmjs.org/@anthropic-ai/claude-code')
        assert data['integrity'].startswith('sha512-')
PY
    npm ci --prefix tools/claude-cli-min --no-audit --no-fund
    minimum="$PWD/tools/claude-cli-min/node_modules/.bin/claude"
    "$minimum" --version | grep -E '^2\.1\.139([[:space:]]|$)'
    GORTEX_TEST_CLAUDE_CLI="$minimum" go test -trimpath ./internal/agents/claudecode -run '^TestPluginOnClaudeCode$' -count=1 -v
    go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.11 -shellcheck= .github/workflows/skill-drift.yml
    ;;
  3)
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --allow-parallel-runners ./cmd/gortex/... ./internal/agents/claudecode/...
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact client-scoped plugin settings %s part %s\n' "$head" "$PART"
