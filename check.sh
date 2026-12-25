#!/bin/bash
# A save that declares a name once more keeps the links that a type check has confirmed. One part: the new test, three runs of it that must fail (without the change, without each of its two
# exceptions), the tests about reused links 5 times with the race detector, it compiles, gofmt, go vet with the tags of both halves, all tests of the resolver and of the query package, the linter.
# Rule, written before the run: every "RESULT" line has to say ok.
set -uo pipefail
FIRST_ONLY=1   # only the new test and the four runs that must fail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=85e60290d5f1f037658b09d5a66ab7f14fa072eb; D=internal/indexer
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
[ "$(git rev-parse "$CHANGE^")" = $BASE ] || { say "BAD the change is not one commit on $BASE"; exit 1; }
grep -q "func addedMember(" $D/incremental_resolve.go || { say "BAD the change is not in there"; exit 1; }
show() {
  echo "--- which"; grep -E '^ *--- (FAIL|SKIP)' "$OUT/last.txt" | sed -E 's/ \([0-9.]+s\)//' | sort | uniq -c | head -n 60
  echo "--- what"; grep -nE '^FAIL|^panic|^fatal error|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:|Error Trace:|Error:|Messages:|expected|actual|^ *[+-] ' "$OUT/last.txt" | cut -c1-330 | head -n "${1:-160}"
}
passes() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "ok   $what ($(clock)): $(grep -c '^ *--- PASS' "$OUT/last.txt") passed, $(tail -n 1 "$OUT/last.txt" | cut -c1-120)"
  else say "BAD  $what ($(clock))"; failed=1; show 200; echo "--- end of the output"; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
saves=(go test -v -count=1 -timeout=20m -run '^TestAddedDeclarationKeepsConfirmedCalls$' ./$D/)
must_fail() {   # <what> <cases that must all be among the failing ones>...
  local what=$1 one missing=; shift
  if "${saves[@]}" >"$OUT/last.txt" 2>&1; then say "BAD  $what: the test passes ($(clock))"; failed=1; return; fi
  for one in "$@"; do grep -E '^ *--- FAIL' "$OUT/last.txt" | grep -qF "/$one" || missing="$missing $one"; done
  if [ -z "$missing" ]; then say "ok   $what: the test fails, with $* ($(clock))"; else say "BAD  $what: these don't fail:$missing ($(clock))"; failed=1; fi
  show 60
}
mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go'); mapfile -t code < <(printf '%s\n' "${files[@]}" | grep -v _test.go)
back() { git checkout -q "$CHANGE" -- "${code[@]}" && git reset -q; [ -z "$(git status --porcelain)" ] || { say "BAD the folder isn't clean again"; failed=1; }; }
echo "change under test: $CHANGE on $BASE"; printf 'changed: %s\n' "${files[@]}"
F=$D/incremental_resolve.go
passes "the new test, once" "${saves[@]}"
git checkout -q $BASE -- "${code[@]}"; git diff --cached --stat
must_fail "without the change" another_type/batch another_type_in_another_file/batch called_twice_on_one_line,_in_another_module/batch called_twice_on_one_line,_in_another_module/file
back
sed -i 's/at := place{bind, e.Line}/at := place{bind, len(counted)}/' $F; git diff --stat; grep -c 'place{bind, len(counted)}' $F
must_fail "with every reference counted" called_twice_on_one_line,_in_another_module/batch called_twice_on_one_line,_in_another_module/file
back
sed -i 's/if references\[bind\] > bind.lines {/if references[bind] < 0 {/' $F; git diff --stat; grep -c 'references\[bind\] < 0' $F
must_fail "without the exception for more references" called_in_the_same_function/batch
back
sed -i 's/OriginLSPResolved && !own {/OriginLSPResolved \&\& (!own || own) {/' $F; git diff --stat; grep -c '(!own || own)' $F
must_fail "without the exception for the type's own member" "the_type's_own_in_place_of_an_embedded_one/batch"
back
[ "${FIRST_ONLY:-}" = 1 ] && exit $failed
passes "the tests about reused links, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=50m \
  -run 'AddedDeclaration|AddedName|AddedMethod|Reuse|Reopen|PerSite|PriorPending|PriorBinding' ./$D/
passes "it compiles" go build -trimpath -o "$OUT/gortex" ./cmd/gortex/
unformatted=$(gofmt -s -l "${files[@]}")
if [ -z "$unformatted" ]; then say "ok   gofmt"; else say "BAD  gofmt $unformatted"; gofmt -s -d $unformatted; failed=1; fi
passes "go vet" go vet ./$D/
for half in 1 2; do passes "go vet, half $half" go vet -tags "gortex_indexer_sharded,gortex_indexer_shard$half" ./$D/; done
passes "all tests of the resolver" go test "${RACE[@]}" -count=1 -timeout=40m ./internal/resolver/...
passes "all tests of the query package" go test "${RACE[@]}" -count=1 -timeout=40m ./internal/query/...
  url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
  (mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
    grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
  passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./$D/
exit $failed
