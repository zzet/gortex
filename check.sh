#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=9d91a7adf35118872ff21bcab53ddddbec48410f
pin=460dea38e0ff0387165c1e50dca7a0b6e96c8395
git fetch -q origin +refs/pull/3748/head:refs/remotes/pinned/3748
test "$(git rev-parse refs/remotes/pinned/3748)" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact" "$pin"
cd "$RUNNER_TEMP/exact"
anchor=$(git merge-base "$base" HEAD)
git diff --check "$anchor" HEAD
mapfile -d '' -t gofiles < <(git diff --name-only --diff-filter=ACMRT -z "$anchor" HEAD -- '*.go')
test "${#gofiles[@]}" -gt 0
test -z "$(gofmt -l "${gofiles[@]}")"
race=(-trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
tags=gortex_mcp_sharded,gortex_mcp_shard2
focus='^TestFacade(OptionsReachTheHandler|GuardAcceptsEverythingCapabilitiesPublishes)$'
case "$PART" in
  1)
    go test "${race[@]}" -tags "$tags" -run "$focus" -count=1 -v ./internal/mcp
    ;;
  2)
    python3 -I - "$RUNNER_TEMP" <<'PY'
import json
from pathlib import Path
import sys

temp = Path(sys.argv[1])
source = Path("internal/mcp/facade_forwarding_test.go").resolve()
text = source.read_text()

def substitute(text, match, additional):
    assert text.count(match) == 1, match
    return text.replace(match, match + additional)

wrong = substitute(text, "\tvar got map[string]any\n", "\tvar observedOperation string\n")
wrong = substitute(wrong, "\t\tgot = cloneArgs(req.GetArguments())\n",
                   '\t\tif observedOperation == "analyze.impact" {\n\t\t\tgot["id"] = "an_unrelated_symbol"\n\t\t}\n')
wrong = substitute(wrong, '\t\t\tname := spec.Facade + "." + spec.Operation\n',
                   '\t\t\tobservedOperation = name\n')
silent = substitute(text, "\t\t\t\t\tres, received, n := call(args)\n", '''
                    if name == "analyze.agent_config" && path == "options.files" && n == 1 {
                        t.Log("INDEPENDENT SUCCESS WITHOUT DISPATCH")
                        res, received, n = mcplib.NewToolResultText("silently skipped"), nil, 0
                    }
''')
for name, contents in (("wrong-target", wrong), ("silent-success", silent)):
    replacement = temp / (name + "_test.go")
    replacement.write_text(contents)
    (temp / (name + ".json")).write_text(json.dumps({"Replace": {str(source): str(replacement)}}))
PY
    for sample in wrong-target silent-success; do
      log="$RUNNER_TEMP/$sample.log"
      if go test "${race[@]}" -tags "$tags" -overlay "$RUNNER_TEMP/$sample.json" -run '^TestFacadeOptionsReachTheHandler$' -count=1 -v ./internal/mcp >"$log" 2>&1; then
        printf 'The test accepted the deliberate %s change\n' "$sample"
        cat "$log"
        exit 1
      fi
      if [[ "$sample" == wrong-target ]]; then
        grep -F 'handler receives id=an_unrelated_symbol' "$log"
      else
        grep -F 'INDEPENDENT SUCCESS WITHOUT DISPATCH' "$log"
        grep -F 'analyze.agent_config options.files' "$log"
        grep -F 'facadeAnsweredWithoutDispatch' "$log"
      fi
    done
    ;;
  3)
    for shard in 1 2; do
      go vet -tags "gortex_mcp_sharded,gortex_mcp_shard$shard" ./internal/mcp
    done
    go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
    lint="$(go env GOPATH)/bin/golangci-lint"
    "$lint" version | grep -E 'version 2\.14\.0( |$)'
    "$lint" run --concurrency 2 --allow-parallel-runners ./internal/mcp
    ;;
  *) exit 2 ;;
esac
printf 'RESULT exact facade forwarding check %s part %s\n' "$pin" "$PART"
