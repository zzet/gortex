#!/bin/bash
# Saves of several files that share one follow-up pass keep what functions used as values led to.
# Part 1 and 2: all tests of the indexer, first and second half, with the race detector. Part 3: the new tests five times with the race detector, and three runs that must fail: without the
# change, without its part for comments, and blind for functions that are gone. Part 4: it compiles, gofmt, go vet with the tags of both halves, all tests of the resolver, the linter.
# Rule, written before the run: every "RESULT" line has to say ok.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=347ea91cb77d036e3d8556b274d78f7931e411f8; D=internal/indexer
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
[ "$(git rev-parse "$CHANGE^")" = $BASE ] || { say "BAD the change is not one commit on $BASE"; exit 1; }
grep -q 'p.fnValue.For(plan.Files, plan.metadataFiles)' $D/capability_prior.go || { say "BAD the change is not in there"; exit 1; }
show() {
  echo "--- which"; grep -E '^ *--- (FAIL|SKIP)' "$OUT/last.txt" | sed -E 's/ \([0-9.]+s\)//' | sort | uniq -c | head -n 60
  echo "--- what"; grep -nE '^FAIL|^panic|^fatal error|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:|Error Trace:|Error:|Messages:|expected|actual|^ *[+-] ' "$OUT/last.txt" | cut -c1-330 | head -n "${1:-160}"
}
passes() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "ok   $what ($(clock)): $(grep -c '^ *--- PASS' "$OUT/last.txt") passed, $(tail -n 1 "$OUT/last.txt" | cut -c1-120)"
  else say "BAD  $what ($(clock))"; failed=1; show 200; echo "--- end of the output"; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
saves=(go test -v -count=1 -timeout=20m -run '^TestJoinedSavesLinkNoFieldUseToAMethodOfTheSameName$' ./$D/)
must_fail() {   # <what> <cases that must be among the failing ones, as a pattern>
  if "${saves[@]}" >"$OUT/last.txt" 2>&1; then say "BAD  $1: the test passes ($(clock))"; failed=1
  elif grep -E '^ *--- FAIL' "$OUT/last.txt" | grep -qE "$2"; then say "ok   $1: the test fails ($(clock))"; show 40
  else say "BAD  $1: the expected cases don't fail ($(clock))"; failed=1; show 40; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go'); mapfile -t code < <(printf '%s\n' "${files[@]}" | grep -v _test.go)
back() { git checkout -q "$CHANGE" -- "${code[@]}"; [ -z "$(git status --porcelain)" ] || { say "BAD the folder isn't clean again"; failed=1; }; }
echo "part ${PART:-1}, change under test: $CHANGE on $BASE"
case ${PART:-1} in
1) passes "all tests of the indexer, first half" env TEST_RACE=true go run ./scripts/ci-test --partition indexer:1/2 ;;
2) passes "all tests of the indexer, second half" env TEST_RACE=true go run ./scripts/ci-test --partition indexer:2/2 ;;
3) passes "the new test with saves, once" "${saves[@]}"
  git checkout -q $BASE -- "${code[@]}"; git diff --cached --stat
  must_fail "without the change" 'the_use_first|a_comment_after_the_use'
  back
  sed -i 's/For(plan.Files, plan.metadataFiles)/For(plan.Files, nil)/' $D/capability_prior.go; git diff --stat
  must_fail "without the part for comments" 'a_comment_after_the_use'
  back
  sed -i 's/_, moved := changed\[name\]; moved {/_, moved := changed[name]; moved \&\& name == "" {/' internal/resolver/fn_value_prior.go; git diff --stat
  must_fail "blind for functions that are gone" 'without_the_function'
  back
  passes "the new tests and the others about shared passes and function values, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=50m \
    -run 'FnValue|Joined|Parked|CapabilityPrior|FieldUse|DerivedInvalidation|DerivedPlan|MetadataOnly|DerivedRows' ./$D/ ./internal/resolver/ ;;
4) printf 'changed: %s\n' "${files[@]}"
  passes "it compiles" go build -trimpath -o "$OUT/gortex" ./cmd/gortex/
  unformatted=$(gofmt -s -l "${files[@]}")
  if [ -z "$unformatted" ]; then say "ok   gofmt"; else say "BAD  gofmt $unformatted"; gofmt -s -d $unformatted; failed=1; fi
  passes "go vet" go vet ./$D/ ./internal/resolver/
  for half in 1 2; do passes "go vet, half $half" go vet -tags "gortex_indexer_sharded,gortex_indexer_shard$half" ./$D/; done
  passes "all tests of the resolver" go test "${RACE[@]}" -count=1 -timeout=40m ./internal/resolver/
  url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
  (mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
    grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
  passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./internal/resolver/ ./$D/ ;;
esac
exit $failed
