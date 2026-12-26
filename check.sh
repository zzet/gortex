#!/usr/bin/env bash
# The tests of a field whose type goes and comes back. Part 1: the merge as it is, part 2: the code of before with the tests of now
# (they should fail), part 3: the release branch alone with the tests of the last check, which look at the use in app after every save.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" GORTEX_TEST_DEEP=0
before=9a352178cd9fbb79fc02d5c07a4718e0224f74eb; release=b74873218e0b62bff05cf88997c22863a04c3945; test=6816181d905db7a6bb162dacaa6112fe425bf36a
case $PART in
2) git diff --name-only $before HEAD^ -- internal | grep '\.go$' | grep -v '_test\.go$' | tee /dev/stderr | xargs git checkout -q $before -- || exit 2;;
3) git worktree add -q ../release $release && cd ../release && git checkout -q $test -- internal/indexer/member_links_test.go || exit 2; git log -1 --format='code of %H';;
esac
git status --short
log=$(mktemp)
go vet ./internal/indexer/ ./internal/resolver/; echo "RESULT vet exit $?"
go test -v -trimpath -count=1 -timeout 40m -run '^(TestWorktreeFieldUsesFindATypeDeclaredInALaterSave|TestFieldUsesFindATypeDeclaredInALaterSave|TestAddedField.*)$' ./internal/indexer/ > "$log" 2>&1; code=$?
grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -vE '^ *--- PASS' | tail -n 1500
grep -E '^ *--- PASS' "$log" | sort | cut -c1-200
echo "RESULT indexer exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"
[ "$PART" = 1 ] || exit 0
exit "$code"
