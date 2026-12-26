#!/usr/bin/env bash
# Single tests of the merge. Part 1: as it is, part 2: with the tests of now and the code of before (they should fail).
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" GORTEX_TEST_DEEP=0
before=9a352178cd9fbb79fc02d5c07a4718e0224f74eb
if [ "$PART" = 2 ]; then
	git diff --name-only $before HEAD^ -- internal | grep '\.go$' | grep -v '_test\.go$' | tee /dev/stderr | xargs git checkout -q $before --
fi
git status --short
log=$(mktemp)
go vet ./internal/indexer/ ./internal/resolver/; echo "RESULT vet exit $?"
go test -v -trimpath -count=1 -timeout 40m -run '^(TestCallsAfterTheirTargetsMoved|TestCallsDoNotStayWithTheOtherMethodOfTheName|TestCSharpCallsGoToTheInheritedMethod|TestGoCalls.*|TestImportersFollowAnAddedFile|TestImportersReadAgainForAnAddedFile|TestWorktreeFieldUsesFindATypeDeclaredInALaterSave|TestFieldUsesFindATypeDeclaredInALaterSave|TestAddedField.*|TestRestartAfterStoppedReconcileReadsOnlyUnreadFiles|TestGoFunctionValuesFollowAnImportThatAJoinedSaveChanges|TestFunctionValues.*)$' ./internal/indexer/ > "$log" 2>&1; code=$?
grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -vE '^ *--- PASS' | tail -n 1500
grep -E '^ *--- PASS' "$log" | sort | cut -c1-200
echo "RESULT indexer exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"
go test -trimpath -count=1 -run 'Version|FnValue|FormerTarget|Rust|Python' ./internal/resolver/ 2>&1 | tail -n 40; echo "RESULT resolver exit ${PIPESTATUS[0]}"
[ "$PART" = 2 ] && exit 0
exit "$code"
