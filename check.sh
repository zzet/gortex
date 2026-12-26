#!/bin/bash
# Small repairs for Rust files: each new test must fail without its repair and pass with it, then the whole packages
# parser/languages, resolver and indexer must pass. Part 2: the same packages without the pull request about glob imports.
set -uo pipefail
base=3094c6f7a18e61700f1e5a761668531cc7713320
before=$(git rev-parse 3542d90ad) || { echo "RESULT BAD no commit before the glob imports"; exit 1; }
own="36e2d1ccd42ce43d3456aa150cd71c8a8f7bc586 88dfacd14530ec8abb019984e1fb1f6b30eeecd3"
F=(-race -count=1 -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false')
echo "tested $(git log -1 --format='%H %s' HEAD^)"; git log --oneline "$base..HEAD^"
bad=0
whole() {
  for p in parser/languages resolver indexer; do
    a=$SECONDS; go test "${F[@]}" -timeout 50m "./internal/$p/..." > "$RUNNER_TEMP/out.txt" 2>&1; c=$?
    if [ $c = 0 ]; then echo "RESULT ok $p, whole package, $((SECONDS-a))s"; else echo "RESULT BAD $p ($((SECONDS-a))s)"; bad=1; grep -E "^ *--- FAIL|^FAIL|panic:|^ok" "$RUNNER_TEMP/out.txt" | head -40; grep -E -A14 "^ *--- FAIL" "$RUNNER_TEMP/out.txt" | cut -c1-260 | head -120; fi
  done
  [ $bad = 0 ] && echo "RESULT ALL OK" || echo "RESULT SOMETHING FAILED"
  exit $bad
}
builds() {
  go build ./... || { echo "RESULT BAD build"; exit 1; }
  go vet ./... || { echo "RESULT BAD vet"; exit 1; }
  x=$(gofmt -l internal/parser/languages internal/resolver internal/indexer); [ -z "$x" ] || { echo "RESULT BAD gofmt $x"; bad=1; }
  echo "RESULT ok build, vet, gofmt after ${SECONDS}s"
}
if [ "$PART" = 2 ]; then
  git checkout -q "$before" && git -c user.name=check -c user.email=check@example.invalid cherry-pick $own > /dev/null || { echo "RESULT BAD the commits don't fit"; exit 1; }
  echo "without the glob imports: $(git rev-parse HEAD), $(git diff --shortstat "$before")"
  builds; whole
fi
builds
# show <name> <want: pass or fail> <exit code> <test pattern in the output>
show() {
  local ran; ran=$(grep -cE -- "^ *--- (PASS|FAIL): $4" "$RUNNER_TEMP/out.txt")
  local got=pass; [ "$3" = 0 ] || got=fail
  if [ "$ran" -gt 0 ] && [ "$got" = "$2" ]; then echo "RESULT ok $1: $got as expected ($ran test lines)"; else echo "RESULT BAD $1: $got, expected $2 ($ran test lines)"; bad=1; fi
  grep -E -- "^ *--- (PASS|FAIL)" "$RUNNER_TEMP/out.txt" | head -60
  [ "$got" = pass ] || grep -vE "^(=== |[0-9]{4}/|\{)" "$RUNNER_TEMP/out.txt" | cut -c1-260 | head -60
}
fixture() { go test "${F[@]}" -v -run '^TestSavedRustFileLinksLikeANewIndex$' ./internal/indexer > "$RUNNER_TEMP/out.txt" 2>&1; }
imports() { go test "${F[@]}" -v -run '^TestRust.*Use.*$/^(function_of_the_test_file|crate_without_a_source|function_that_only_the_parent)' ./internal/resolver > "$RUNNER_TEMP/out.txt" 2>&1; }
fixture; show "fixture module, with its repair" pass $? TestSavedRustFileLinksLikeANewIndex
imports; show "imports in the crate, with their repair" pass $? '[^ ]*/(function_of|crate_without|function_that)[^ ]*'
f=internal/resolver/rust_test_mounts.go; git checkout -q "$base" -- $f; fixture; show "fixture module, without its repair" fail $? TestSavedRustFileLinksLikeANewIndex; git checkout -q HEAD^ -- $f
f="internal/resolver/rust_use_function.go internal/resolver/rust_glob_use_function.go"; git checkout -q "$base" -- $f; imports; show "imports in the crate, without their repair" fail $? '[^ ]*/(function_of|crate_without|function_that)[^ ]*'; git checkout -q HEAD^ -- $f
git diff --quiet HEAD^ -- internal || { echo "RESULT BAD the tree isn't back"; exit 1; }
echo "RESULT new tests done after ${SECONDS}s"
whole
