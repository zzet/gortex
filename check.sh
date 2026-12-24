#!/bin/bash
# Two commits about saving a file that other files use. The first keeps the overrides rows that other files record into the saved file.
# The second keeps a save from deriving everything again only because calls in other files are bound again.
# Part 1: format, vet and lint, each commit on its own; the new tests and those of the earlier change to the same code, race detector on.
# Part 2: the new tests without the change, and with single pieces of it taken out. Each time the tests named beside it have to fail.
# Part 3 and 4: all tests of the package, one half each, race detector on, as in CI.
set -uo pipefail
PART=${PART:-1}
new=$(git rev-parse HEAD^); first=$(git rev-parse HEAD^^); before=$(git rev-parse HEAD^^^)
for c in "$before" "$first" "$new"; do git log -1 --format='%h %s' "$c"; done
W=$RUNNER_TEMP/w; mkdir -p "$W/tmp"; export TMPDIR=$W/tmp
git worktree add -q --detach "$W/src" "$new" && cd "$W/src" || exit 1
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false')
T='^(TestPerSaveBatchRestoresReparsedFilesDerivedRows|TestPerSaveFallbackRestoresDerivedRows|TestPlanLeavesOutReboundCallers|TestCallersOfAChangedExportCountAsChanged|TestDerivedRowsSurviveJoinedSaves|TestMethodsOnlyFileUpdatesItsTypesHierarchy|TestGoModuleChangeSurvivesAJoinedSave|TestParkedCatchupWritesReboundFacts)$'
build() { go test -c -o "$W/$1" "${@:2}" ./internal/indexer 2> "$W/build.txt" || { echo "RESULT BAD build $1"; grep -v 'tree-sitter\|TOKEN_COUNT\|note:\|^ *|\|In file included\|^ *[0-9]* |' "$W/build.txt" | head -60; return 1; }; }
run() { # words, program, how often
  local begin=$SECONDS
  (cd internal/indexer && "$W/$2" -test.v -test.count="$3" -test.timeout 25m -test.run "$T" > "$W/$2.txt" 2>&1); rc=$?
  echo "RESULT $1 | exit $rc | $((SECONDS - begin)) s | tests: $(grep -c '^--- PASS' "$W/$2.txt") passed, $(grep -c '^--- FAIL' "$W/$2.txt") failed | parts: $(grep -c '^    --- PASS' "$W/$2.txt") passed, $(grep -c '^    --- FAIL' "$W/$2.txt") failed"
  grep -E '^ *--- FAIL|panic:|DATA RACE|timed out' "$W/$2.txt" | sort | uniq -c | head -80
  [ $rc = 0 ] || grep -vE '^(=== |\{|    --- PASS|--- PASS)' "$W/$2.txt" | cut -c1-1500 | head -"${4:-600}"
}

if [ "$PART" = 1 ]; then
  bad=$(gofmt -l $(git diff --name-only --diff-filter=d "$before" "$new" -- '*.go')); [ -z "$bad" ] && echo "RESULT ok   gofmt" || echo "RESULT BAD gofmt: $bad"
  for c in "$first" "$new"; do
    git checkout -q --detach "$c"
    for h in 1 2; do
      go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" ./internal/indexer > "$W/vet.txt" 2>&1 && echo "RESULT ok   go vet of $(git log -1 --format=%h), half $h" || { echo "RESULT BAD go vet of $(git log -1 --format=%h), half $h"; grep -v 'tree-sitter\|TOKEN_COUNT\|note:\|^ *|\|In file included\|^ *[0-9]* |' "$W/vet.txt" | head -60; }
    done
  done
  build new "${RACE[@]}" && run "with the change, race detector" new 3
  git checkout -q --detach "$first"
  build first && run "the first commit alone, with its tests" first 1
  git checkout -q --detach "$new"
  go vet ./cmd/... ./internal/mcp > "$W/vet.txt" 2>&1 && echo "RESULT ok   go vet of the packages that use it" || { echo "RESULT BAD go vet of the packages that use it"; tail -40 "$W/vet.txt"; }
  GOBIN=$W go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 || echo "RESULT BAD no lint program"
  GOMEMLIMIT=9GiB "$W/golangci-lint" run --timeout=20m --new-from-rev "$before" ./internal/indexer/ && echo "RESULT ok   lint" || echo "RESULT BAD lint"
  exit 0
fi

if [ "$PART" = 2 ]; then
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
  # The tests that compile there, on the code before both commits.
  git checkout -q "$before" -- $(git diff --name-only "$before" "$new" -- internal/indexer | grep -v _test.go)
  rm internal/indexer/derived_invalidation_callers_test.go
  build without && run "both commits taken out" without 1 200 && wants "both commits" '/bodies_and_rebound_caller/standalone' '/bodies_and_rebound_caller/multi' '/parent_body/standalone' '/parent_body/multi' '/typescript_parent_body/standalone' '/typescript_parent_body/multi' '/methods_and_new_function/standalone' '/methods_and_new_function/multi'
  git reset -q --hard "$new"
  without "the list has no effect" derived_invalidation.go 's/return filesExcept\(p\.Files, p\.callerFiles\)/return p.Files/' 'TestPlanLeavesOutReboundCallers' '/bodies_and_rebound_caller/standalone' '/bodies_and_rebound_caller/multi'
  without "a changed export makes no difference" indexer.go 's/if markerBatch\.exportsChanged \{/if false {/' 'TestCallersOfAChangedExportCountAsChanged/export'
  without "a joined save does not take a file off the list" derived_invalidation.go 's/append\(slices\.Clone\(p\.changedFiles\(\)\), other\.changedFiles\(\)\.\.\.\)/p.changedFiles()/' 'TestPlanLeavesOutReboundCallers/read_again_by_a_joined_save'
  without "a retry keeps the list" derived_invalidation.go 's/plan\.HierarchyUnchanged, plan\.callerFiles, r\.capabilityPrior = nil, nil, nil/plan.HierarchyUnchanged, r.capabilityPrior = nil, nil/' 'TestPlanLeavesOutReboundCallers/retried'
  perl -0pi -e 's/changed := merged\.changedFiles\(\)/changed := merged.structuralFiles/' internal/indexer/incremental_derived.go
  without "a deleted file does not count" derived_invalidation.go 's/files := p\.changedFiles\(\)/files := p.structuralFiles/; s/prior\.covers\(p\.changedFiles\(\)\)/prior.covers(p.structuralFiles)/' '/bodies_and_rebound_caller_and_deleted_method/multi' "TestDerivedRowsSurviveJoinedSaves/a_type_saved,_then_its_method.s_file_deleted"
  without "rows of other files are not kept" capability_prior.go 's/ && edge\.Kind != graph\.EdgeOverrides \{/ {/' '/parent_body/standalone' '/parent_body/multi' '/typescript_parent_body/standalone' '/typescript_parent_body/multi' '/parent_bodies_and_rebound_caller/multi'
  without "rows are put back only if the save names a type" incremental_derived.go 's/if merged\.hierarchyUnchanged\(\) && prior\.covers\(changed\) \{/if merged.hierarchyUnchanged() && prior.covers(changed) && (!merged.Flags.Has(DerivedInvalidatesDeclarations) || len(merged.TypeIDs) > 0) {/' '/methods_and_new_function/standalone' '/methods_and_new_function/multi'
  exit 0
fi

half=indexer:$((PART - 2))/2
begin=$SECONDS; TEST_RACE=true go run ./scripts/ci-test --partition $half > "$W/suite.txt" 2>&1; rc=$?
echo "RESULT $([ $rc = 0 ] && echo 'ok  ' || echo 'BAD ') tests $half with the race detector, exit $rc, $((SECONDS - begin)) s, failed before a rerun: $(grep -cE '^ *--- FAIL' "$W/suite.txt")"
grep -E '^ *--- FAIL' "$W/suite.txt" | sort | uniq -c
grep -E -B60 -A20 '^ *--- FAIL|DATA RACE|^panic:' "$W/suite.txt" | cut -c1-1500 | head -900
tail -3 "$W/suite.txt"
exit 0
