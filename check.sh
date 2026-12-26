#!/bin/bash
# Small repairs for saved and new Rust files: each new test must fail without its repair and pass with it,
# then the whole packages parser/languages, resolver and indexer must pass.
set -uo pipefail
base=f86653595e9ea365df98c13440e9cb24092c9f38
F=(-race -count=1 -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false')
echo "tested $(git log -1 --format='%H %s' HEAD^)"; git log --oneline "$base..HEAD^"
bad=0
if [ "$PART" = 2 ]; then  # the state after the first five requests, on its own
  first=85b7a1ef94e5ee7b90b2ba1b19f0adba5e7733c8
  git checkout -q "$first" || { echo "RESULT BAD checkout"; exit 1; }
  go build ./... && go vet ./... && echo "RESULT ok build and vet of $first after ${SECONDS}s" || { echo "RESULT BAD build or vet of $first"; exit 1; }
  exit 0
fi
go build ./... || { echo "RESULT BAD build"; exit 1; }
go vet ./... || { echo "RESULT BAD vet"; exit 1; }
x=$(gofmt -l internal/parser/languages internal/resolver internal/indexer); [ -z "$x" ] || { echo "RESULT BAD gofmt $x"; bad=1; }
echo "RESULT ok build, vet, gofmt after ${SECONDS}s"
go test -c "${F[@]:0:1}" "${F[@]:2}" -o "$RUNNER_TEMP/indexer.test" ./internal/indexer || { echo "RESULT BAD indexer test build"; exit 1; }
saved() { (cd internal/indexer && "$RUNNER_TEMP/$1" -test.count=1 -test.v -test.timeout=10m -test.run "$2") > "$RUNNER_TEMP/out.txt" 2>&1; }
# show <name> <want: pass or fail> <exit code> <test pattern in the output>
show() {
  local ran; ran=$(grep -cE -- "^ *--- (PASS|FAIL): $4" "$RUNNER_TEMP/out.txt")
  local got=pass; [ "$3" = 0 ] || got=fail
  if [ "$ran" -gt 0 ] && [ "$got" = "$2" ]; then echo "RESULT ok $1: $got as expected ($ran test lines)"; else echo "RESULT BAD $1: $got, expected $2 ($ran test lines)"; bad=1; fi
  grep -E -- "^ *--- (PASS|FAIL)" "$RUNNER_TEMP/out.txt"
  [ "$got" = pass ] || grep -vE "^(=== |[0-9]{4}/|\{)" "$RUNNER_TEMP/out.txt" | cut -c1-260 | head -60
}
use='^TestSavedRustFileLinksLikeANewIndex$/^only_the_use_line'
mod='^TestSavedRustFileLinksLikeANewIndex$/^module_of_a_fixture'
saved indexer.test "$use"; show "use line, with its repair" pass $? TestSavedRustFileLinksLikeANewIndex
saved indexer.test "$mod"; show "fixture module, with its repair" pass $? TestSavedRustFileLinksLikeANewIndex
go test "${F[@]}" -v -run '^TestRustValuePathKeepsItsType$' ./internal/resolver > "$RUNNER_TEMP/out.txt" 2>&1; show "type of a value path, with its repair" pass $? TestRustValuePathKeepsItsType
# Each repair alone goes back to the version before it.
without() { git checkout -q "$base" -- "$1"; }
again() { git checkout -q HEAD^ -- "$1"; }
f=internal/indexer/incremental_resolve.go; without $f
go test -c "${F[@]:0:1}" "${F[@]:2}" -o "$RUNNER_TEMP/one.test" ./internal/indexer && { saved one.test "$use"; show "use line, without its repair" fail $? TestSavedRustFileLinksLikeANewIndex; } || { [ -f "$RUNNER_TEMP/one.test" ] || { echo "RESULT BAD build without $f"; bad=1; }; }
again $f; f=internal/resolver/rust_test_mounts.go; without $f; rm -f "$RUNNER_TEMP/one.test"
go test -c "${F[@]:0:1}" "${F[@]:2}" -o "$RUNNER_TEMP/one.test" ./internal/indexer && { saved one.test "$mod"; show "fixture module, without its repair" fail $? TestSavedRustFileLinksLikeANewIndex; } || { [ -f "$RUNNER_TEMP/one.test" ] || { echo "RESULT BAD build without $f"; bad=1; }; }
again $f; f=internal/parser/languages/rust_typeuse.go; without $f
go test "${F[@]}" -v -run '^TestRustValuePathKeepsItsType$' ./internal/resolver > "$RUNNER_TEMP/out.txt" 2>&1; show "type of a value path, without its repair" fail $? TestRustValuePathKeepsItsType
again $f; git diff --quiet HEAD^ -- internal || { echo "RESULT BAD the tree isn't back"; exit 1; }
echo "RESULT new tests done after ${SECONDS}s"
for p in parser/languages resolver indexer; do
  a=$SECONDS; go test "${F[@]}" -timeout 50m "./internal/$p/..." > "$RUNNER_TEMP/out.txt" 2>&1; c=$?
  if [ $c = 0 ]; then echo "RESULT ok $p, whole package, $((SECONDS-a))s"; else echo "RESULT BAD $p ($((SECONDS-a))s)"; bad=1; grep -E "^ *--- FAIL|^FAIL|panic:|^ok" "$RUNNER_TEMP/out.txt" | head -40; grep -E -A14 "^ *--- FAIL" "$RUNNER_TEMP/out.txt" | cut -c1-260 | head -120; fi
done
[ $bad = 0 ] && echo "RESULT ALL OK" || echo "RESULT SOMETHING FAILED"
exit $bad
