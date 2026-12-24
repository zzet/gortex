#!/bin/bash
# More tests for a save of a file that other files use: the second round of a save in a linked worktree, which reads the importing files again;
# a method overridden in a file that did not change; and a file that others import as a module (import * as x). Vet of both halves, the tests three
# times with the race detector, and the tests with single pieces of the two commits before taken out: the ones named beside them have to fail then.
set -uo pipefail
PART=${PART:-1}
new=$(git rev-parse HEAD^); before=$(git rev-parse HEAD^^)
for c in "$before" "$new"; do git log -1 --format='%h %s' "$c"; done
W=$RUNNER_TEMP/w; mkdir -p "$W/tmp"; export TMPDIR=$W/tmp
git worktree add -q --detach "$W/src" "$new" && cd "$W/src" || exit 1
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false')
T='^(TestEditDeltaDependents.*|TestEditDeltaKeepsTheOverridesRowOfAnotherFile|TestPerSaveBatchRestoresReparsedFilesDerivedRows)$'
build() { go test -c -o "$W/$1" "${@:2}" ./internal/indexer 2> "$W/build.txt" || { echo "RESULT BAD build $1"; grep -v 'tree-sitter\|TOKEN_COUNT\|note:\|^ *|\|In file included\|^ *[0-9]* |' "$W/build.txt" | head -60; return 1; }; }
run() { # words, program, how often
  local begin=$SECONDS
  (cd internal/indexer && "$W/$2" -test.v -test.count="$3" -test.timeout 25m -test.run "$T" > "$W/$2.txt" 2>&1); rc=$?
  echo "RESULT $1 | exit $rc | $((SECONDS - begin)) s | tests: $(grep -c '^--- PASS' "$W/$2.txt") passed, $(grep -c '^--- FAIL' "$W/$2.txt") failed | parts: $(grep -c '^    --- PASS' "$W/$2.txt") passed, $(grep -c '^    --- FAIL' "$W/$2.txt") failed"
  grep -E '^ *--- FAIL|panic:|DATA RACE|timed out' "$W/$2.txt" | sort | uniq -c | head -80
  [ $rc = 0 ] || grep -vE '^(=== |\{|    --- PASS|--- PASS)' "$W/$2.txt" | cut -c1-1500 | head -"${4:-600}"
}

bad=$(gofmt -l $(git diff --name-only --diff-filter=d "$before" "$new" -- '*.go')); [ -z "$bad" ] && echo "RESULT ok   gofmt" || echo "RESULT BAD gofmt: $bad"
build new "${RACE[@]}" && run "with the change, race detector" new 3
wants() { # words, then one pattern per test that has to fail
  local words=$1 missing=""; shift
  for p in "$@"; do grep -qE -- "--- FAIL: .*$p" "$W/without.txt" || missing="$missing $p"; done
  [ -z "$missing" ] && echo "RESULT ok   fails as it should: $words" || echo "RESULT BAD still passes: $words:$missing"
}
without() { # words, file, perl expression, tests that have to fail
  local words=$1 file=internal/indexer/$2; perl -0pi -e "$3" "$file"
  if git diff --quiet -- "$file"; then echo "RESULT BAD nothing was taken out: $words"; git checkout -q -- .; return; fi
  git diff -U0 | grep '^[-+][^-+]'
  build without && run "without: $words" without 1 60 && wants "$words" "${@:4}"
  git checkout -q -- .
}
without "the list has no effect" derived_invalidation.go 's/return filesExcept\(p\.Files, p\.callerFiles\)/return p.Files/' 'TestEditDeltaDependentsRoundDerivesNothingForReboundCallers' '/bodies_and_rebound_caller/standalone'
grep -qE -- '--- FAIL: .*/body_behind_module_import' "$W/without.txt" && echo "RESULT note the call behind the module import is bound again as well" || echo "RESULT note the call behind the module import names no further file"
without "rows of other files are not kept" capability_prior.go 's/ && edge\.Kind != graph\.EdgeOverrides \{/ {/' 'TestEditDeltaKeepsTheOverridesRowOfAnotherFile'
for h in 1 2; do
  go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" ./internal/indexer > "$W/vet.txt" 2>&1 && echo "RESULT ok   go vet, half $h" || { echo "RESULT BAD go vet, half $h"; grep -v 'tree-sitter\|TOKEN_COUNT\|note:\|^ *|\|In file included\|^ *[0-9]* |' "$W/vet.txt" | head -60; }
done
exit 0
