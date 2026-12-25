#!/bin/bash
# A save keeps the call errs.Error() of a package apart from err.Error() in the same function. Compiles the change, runs its test with the race
# detector (5 times), runs it again without the change and without each part of it, then all tests of the indexer and the resolver, go vet and the linter.
# Rule, written before the run: every "RESULT" line has to say ok. Without the change, and without each of its parts, the test must fail.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=b4f7f96e3444a23d35b4d7255b944dfc4207737b; D=internal/indexer
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
git merge-base --is-ancestor $BASE "$CHANGE" && [ "$(git rev-list --count $BASE.."$CHANGE")" = 3 ] || { say "BAD the change is not three commits on $BASE"; exit 1; }
grep -q 'the use of a type never names its package' $D/incremental_resolve.go || { say "BAD the change is not in there"; exit 1; }
show() {
  echo "--- which"; grep -E '^ *--- (FAIL|PASS|SKIP)' "$OUT/last.txt" | sed -E 's/ \([0-9.]+s\)//' | grep -v PASS | sort | uniq -c | head -n 60
  echo "--- what"; grep -nE '^FAIL|^panic|^fatal error|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:|_test\.go:[0-9]+:|Error Trace:|Error:|Messages:|expected|actual|^ *[+-] ?\(string\)|^ *[+-] |no edge|does not call' "$OUT/last.txt" | cut -c1-330 | head -n "${1:-160}"
}
passes() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "ok   $what ($(clock)): $(grep -c '^ *--- PASS' "$OUT/last.txt") passed, $(tail -n 1 "$OUT/last.txt" | cut -c1-120)"
  else say "BAD  $what ($(clock))"; failed=1; show 200; echo "--- end of the output"; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
must_fail() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "BAD  $what: the test passes ($(clock))"; failed=1
  elif grep -qE '^ *--- FAIL' "$OUT/last.txt"; then say "ok   $what: the test fails ($(clock))"; show 60
  else say "BAD  $what: no answer ($(clock))"; failed=1; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
NEW='^(TestSavesKeepPackageCallsApartFromMembers|TestSavesKeepMembersApartFromBareNames|TestReuse.*|TestPriorBindings.*)$'
one=(go test -v -count=1 -timeout=20m -run '^TestSavesKeepPackageCallsApartFromMembers$' ./$D/)
echo "part ${PART:-1}, change under test: $CHANGE on $BASE"
case ${PART:-1} in
1)
  mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go'); printf 'changed: %s\n' "${files[@]}"
  passes "it compiles" go build -trimpath -o "$OUT/gortex" ./cmd/gortex/
  unformatted=$(gofmt -s -l "${files[@]}")
  if [ -z "$unformatted" ]; then say "ok   gofmt"; else say "BAD  gofmt $unformatted"; gofmt -s -d $unformatted; failed=1; fi
  passes "the new test once" "${one[@]}"
  passes "the new test and its neighbours, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=30m -run "$NEW" ./$D/
  git checkout -q $BASE -- $D/incremental_resolve.go $D/edit_delta_prior_bindings.go
  must_fail "without the change" "${one[@]}"
  git checkout -q "$CHANGE" -- $D/incremental_resolve.go
  must_fail "without the part for the links that a save keeps by their line" "${one[@]}"
  git checkout -q "$CHANGE" -- $D/edit_delta_prior_bindings.go
  sed -i 's/(otherGoForm(e, v.target) || otherGoPackage(e, v.semanticMeta))/otherGoForm(e, v.target)/' $D/incremental_resolve.go; git diff --stat
  must_fail "without the part for the links that a save keeps by their name" "${one[@]}"
  git checkout -q "$CHANGE" -- $D/incremental_resolve.go
  python3 - <<'PY'
p = 'internal/indexer/incremental_resolve.go'
s = open(p).read()
a = '\tsemMeta := reuseSemanticMeta(e)\n\tif !includeSemanticMeta {\n\t\tfor _, key := range reuseSemanticMetaKeys {\n\t\t\tdelete(semMeta, key)\n\t\t}\n\t}\n'
assert s.count(a) == 1
open(p, 'w').write(s.replace(a, '\tvar semMeta map[string]any\n\tif includeSemanticMeta {\n\t\tsemMeta = reuseSemanticMeta(e)\n\t}\n'))
PY
  must_fail "without the note in the single-file path" "${one[@]}"
  git checkout -q "$CHANGE" -- $D
  sed -i 's/if e.Kind != graph.EdgeCalls && !strings.HasPrefix(name, "\*\.")/if !strings.HasPrefix(name, "*.")/' $D/incremental_resolve.go; git diff --stat
  must_fail "without the part for a call that names no package" "${one[@]}"
  git checkout -q "$CHANGE" -- $D
  sed -i '/if e.Kind != graph.EdgeCalls && !strings.HasPrefix(name/,/^\t}/d' $D/incremental_resolve.go; git diff --stat
  must_fail "with that part for types as well" "${one[@]}"
  git checkout -q "$CHANGE" -- $D
  passes "go vet" go vet ./$D/ ./internal/resolver/ ;;
2) passes "all tests of the indexer, first half" env TEST_RACE=true go run ./scripts/ci-test --partition indexer:1/2 ;;
3) passes "all tests of the indexer, second half" env TEST_RACE=true go run ./scripts/ci-test --partition indexer:2/2 ;;
4) passes "all tests of the resolver" go test "${RACE[@]}" -count=1 -timeout=40m ./internal/resolver/ ./internal/semantic/goanalysis/
  url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
  (mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
    grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
  passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./internal/resolver/ ./internal/indexer/ ;;
esac
exit $failed
