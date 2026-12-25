#!/bin/bash
# Folding a chain of layers ignored a layer's marker for a symbol if the same layer also claims the file of the
# symbol (#2769). Part 1: the fix on main. Part 2: the same change on top of the open pull request #2984, which
# changes the fold as well. Both: build, vet, the tests, and the tests again without each half of the fix, where
# they have to fail.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/fold
mkdir -p "$work"
if [ -z "${COPIED:-}" ]; then # part 2 checks out another commit, which has no check.sh
  cp "$0" "$work/check.sh"
  COPIED=1 exec bash "$work/check.sh"
fi
batch=f425cc9d091208368405eeda50c456a06a19de49
fix=$(git rev-parse HEAD^)
race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
store=./internal/graph/store_sqlite
failed=()

step() { # <name> <command...>: runs it, shows the end of its output, or the failures
  local name=$1 from=$SECONDS
  shift
  echo "===== $name"
  if "$@" > "$work/step.log" 2>&1; then
    tail -n 12 "$work/step.log"
    echo "RESULT ok: $name ($((SECONDS - from)) s)"
  else
    failed+=("$name")
    grep -nE -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$work/step.log" | head -60
    grep -A25 'Error Trace' "$work/step.log" | head -120
    tail -n 40 "$work/step.log"
    echo "RESULT FAILED: $name ($((SECONDS - from)) s)"
  fi
}

without() { # <name> <file> <text> <replacement> <package> <test>: the test must fail when this half of the fix is gone
  local name=$1 file=$2 old=$3 new=$4 package=$5 test=$6 from=$SECONDS
  cp "$file" "$work/kept"
  if ! OLD=$old NEW=$new python3 - "$file" <<'PY'
import os
import sys
text = open(sys.argv[1]).read()
old, new = os.environ['OLD'], os.environ['NEW']
assert text.count(old) == 1, (sys.argv[1], text.count(old))
open(sys.argv[1], 'w').write(text.replace(old, new))
PY
  then
    failed+=("without: $name")
    echo "RESULT FAILED: the text to replace is not there once: $name"
    return
  fi
  if go test -count=1 -run "^$test\$" "$package" > "$work/without.log" 2>&1; then
    failed+=("without: $name")
    echo "RESULT NOT NOTICED: $name, $test still passes ($((SECONDS - from)) s)"
  elif grep -q -- "--- FAIL: $test" "$work/without.log"; then
    echo "RESULT noticed: $name, $test fails ($((SECONDS - from)) s)"
    grep -E 'the fold serves|folded edges =|Error:|expected|actual' "$work/without.log" | cut -c1-600 | head -8
  else
    failed+=("without: $name")
    echo "RESULT did not run: $name, $test"
    tail -n 30 "$work/without.log"
  fi
  cp "$work/kept" "$file"
}

vet() { # the tests of the indexer are compiled in two halves
  go build ./... || return 1
  go vet "$store" ./internal/graphview || return 1
  for n in 1 2; do
    go vet -tags "gortex_indexer_sharded gortex_indexer_shard$n" ./internal/indexer || return 1
  done
}

lint() {
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 || return 1
  "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m "$store/..." ./internal/indexer/...
}

if [ "$PART" = 2 ]; then
  git checkout -q --detach "$batch" || { echo "RESULT FAILED: the commit of #2984 is not there"; exit 1; }
  git cherry-pick -n "$fix" || { echo "RESULT FAILED: the fix has a conflict with #2984"; git diff | head -60; exit 1; }
fi
echo "tested: $(git rev-parse HEAD) with"
git diff --stat "$fix^" "$fix"
echo "in the tree:"
git diff --stat HEAD

step "build and vet" vet
[ -z "$(gofmt -l "$store" internal/indexer | tee "$work/fmt")" ] || { failed+=(gofmt); cat "$work/fmt"; }
step "the changed tests of the store, five times" go test "${race[@]}" -count=5 -timeout=20m -run '^(TestFlattenGenerationChain|TestChainFold)' "$store"
step "the new test of the indexer, five times" go test "${race[@]}" -count=5 -timeout=20m -run '^TestFoldOf' ./internal/indexer

without "the marker in the one-step fold" "$store/payload_generation_flatten.go" \
  $'\t\t\thiddenSources[id] = struct{}{}\n\t\t}\n\t\tfor id, kind := range masks.identity {' \
  $'\t\t\tif !idInPaths(id, masks.covered) {\n\t\t\t\thiddenSources[id] = struct{}{}\n\t\t\t}\n\t\t}\n\t\tfor id, kind := range masks.identity {' \
  "$store" TestFlattenGenerationChainAppliesEachLayerRule
without "the marker in the one-step fold" "$store/payload_generation_flatten.go" \
  $'\t\t\thiddenSources[id] = struct{}{}\n\t\t}\n\t\tfor id, kind := range masks.identity {' \
  $'\t\t\tif !idInPaths(id, masks.covered) {\n\t\t\t\thiddenSources[id] = struct{}{}\n\t\t\t}\n\t\t}\n\t\tfor id, kind := range masks.identity {' \
  ./internal/indexer TestFoldOfAMarkedSymbolAtAClaimedPathIsAccepted
without "the marker in the stepped fold" "$store/chain_fold.go" \
  $'\t\t\t\tf.hiddenSources[id] = struct{}{}\n\t\t\t}\n\t\t\tfor id, kind := range f.masks.identity {' \
  $'\t\t\t\tif !idInPaths(id, f.masks.covered) {\n\t\t\t\t\tf.hiddenSources[id] = struct{}{}\n\t\t\t\t}\n\t\t\t}\n\t\t\tfor id, kind := range f.masks.identity {' \
  "$store" TestChainFoldInStepsEqualsTheOneShotFlatten

step "graphview" go test "${race[@]}" -count=1 -timeout=20m ./internal/graphview
step "the tests of folds and layers in the indexer" go test "${race[@]}" -count=1 -timeout=45m -run 'Fold|Flatten|DirtyChain|Overlay|Import' ./internal/indexer
if [ "$PART" = 1 ]; then
  step lint lint
  step "the whole store package" env TEST_RACE=true go run ./scripts/ci-test --partition store
else
  step "the store's tests of folds, layers and copies" go test "${race[@]}" -count=1 -timeout=30m -run 'Fold|Flatten|Generation|Contract' "$store"
fi

echo "FAILED: ${#failed[@]}"
printf '  %s\n' "${failed[@]:-none}"
[ ${#failed[@]} = 0 ] && echo "RESULT GREEN: part $PART" || { echo "RESULT RED: part $PART"; exit 1; }
