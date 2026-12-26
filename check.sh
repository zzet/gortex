#!/bin/bash
# The Rust series on the release state. Part 1: build, vet, new tests without and with their repair, and whole packages.
# Parts 2 and 3: the indexer tests in the two halves that CI uses, with race detection.
set -uo pipefail
echo "tested $(git log -1 --format='%H %s' HEAD^)"
if [ "$PART" != 1 ]; then
  git checkout -q HEAD^ || { echo "RESULT BAD checkout"; exit 1; }
  half=$((PART - 1))
  TEST_RACE=true go run ./scripts/ci-test --partition "indexer:$half/2" > "$RUNNER_TEMP/out.txt" 2>&1; c=$?
  grep -E "^ok|^FAIL|panic:|^ *--- FAIL" "$RUNNER_TEMP/out.txt" | cut -c1-200 | head -40
  if [ $c = 0 ]; then echo "RESULT ok indexer $half/2 after ${SECONDS}s"; else echo "RESULT BAD indexer $half/2 after ${SECONDS}s"; grep -E -A14 "^ *--- FAIL" "$RUNNER_TEMP/out.txt" | cut -c1-260 | head -120; tail -5 "$RUNNER_TEMP/out.txt" | cut -c1-260; fi
  exit $c
fi
F=(-race -count=1 -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false')
bad=0
go build ./... || { echo "RESULT BAD build"; exit 1; }
go vet ./... || { echo "RESULT BAD vet"; exit 1; }
x=$(gofmt -l internal cmd); [ -z "$x" ] || { echo "RESULT BAD gofmt $x"; bad=1; }
echo "RESULT ok build, vet, gofmt after ${SECONDS}s"
# try <name> <want: pass or fail> <test pattern>
try() {
  go test "${F[@]}" -v -run "$3" ./internal/resolver > "$RUNNER_TEMP/out.txt" 2>&1; c=$?
  ran=$(grep -cE -- "^ *--- (PASS|FAIL): " "$RUNNER_TEMP/out.txt"); got=pass; [ $c = 0 ] || got=fail
  if [ "$ran" -gt 0 ] && [ $got = "$2" ]; then echo "RESULT ok $1: $got as expected ($ran test lines)"; else echo "RESULT BAD $1: $got, expected $2 ($ran test lines)"; bad=1; fi
  grep -E -- "^ *--- (PASS|FAIL)" "$RUNNER_TEMP/out.txt" | head -20
}
uses='^TestRust.*Use.*$/^(function_of_the_test_file|crate_without_a_source|function_that_only_the_parent)'
try "imports in the crate, with their repair" pass "$uses"
f="internal/resolver/rust_use_function.go internal/resolver/rust_glob_use_function.go"
git checkout -q 8042a9595441b649afa9b37b8308d7d027a97ccc -- $f; try "imports in the crate, without their repair" fail "$uses"; git checkout -q HEAD^ -- $f
git diff --quiet HEAD^ -- internal || { echo "RESULT BAD the tree isn't back"; exit 1; }
for p in parser/languages resolver analysis; do
  a=$SECONDS; go test "${F[@]}" -timeout 40m "./internal/$p/..." > "$RUNNER_TEMP/out.txt" 2>&1; c=$?
  if [ $c = 0 ]; then echo "RESULT ok $p, whole package, $((SECONDS-a))s"; else echo "RESULT BAD $p ($((SECONDS-a))s)"; bad=1; grep -E "^ *--- FAIL|^FAIL|panic:" "$RUNNER_TEMP/out.txt" | head -40; grep -E -A14 "^ *--- FAIL" "$RUNNER_TEMP/out.txt" | cut -c1-260 | head -80; fi
done
go test "${F[@]}" -run Rust ./internal/mcp > "$RUNNER_TEMP/out.txt" 2>&1 && echo "RESULT ok mcp, tests about Rust" || { echo "RESULT BAD mcp"; bad=1; tail -40 "$RUNNER_TEMP/out.txt" | cut -c1-260; }
[ $bad = 0 ] && echo "RESULT ALL OK after ${SECONDS}s" || echo "RESULT SOMETHING FAILED after ${SECONDS}s"
exit $bad
