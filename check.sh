#!/bin/bash
# A save that declares a name once more keeps the links that a type check has confirmed, except where the new declaration may be meant. Two parts. 1: the new tests, and runs of them that must
# fail: without the change, without each of its conditions. 2: the tests about reused links and saves 5 times with the race detector, it compiles, gofmt, go vet with the tags of both halves, the linter.
# Rule, written before the run: every "RESULT" line has to say ok.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"
CHANGE=$(git rev-parse HEAD^); BASE=85e60290d5f1f037658b09d5a66ab7f14fa072eb; D=internal/indexer
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
OUT=$RUNNER_TEMP/out; mkdir -p "$OUT"; failed=0
say() { echo "RESULT $*"; }
clock() { printf '%dm%02ds' $((SECONDS / 60)) $((SECONDS % 60)); }
git merge-base --is-ancestor $BASE "$CHANGE" || { say "BAD the change is not on $BASE"; exit 1; }
grep -q "func mayMeanAddedMember(" $D/incremental_resolve.go || { say "BAD the change is not in there"; exit 1; }
show() {
  echo "--- which"; grep -E '^ *--- (FAIL|SKIP)' "$OUT/last.txt" | sed -E 's/ \([0-9.]+s\)//' | sort | uniq -c | head -n 60
  echo "--- what"; grep -nE '^FAIL|^panic|^fatal error|DATA RACE|^[^ ]+\.go:[0-9]+:[0-9]+:|Error Trace:|Error:|Messages:|expected|actual|^ *[+-] ' "$OUT/last.txt" | cut -c1-330 | head -n "${1:-160}"
}
passes() {
  local what=$1; shift
  if "$@" >"$OUT/last.txt" 2>&1; then say "ok   $what ($(clock)): $(grep -c '^ *--- PASS' "$OUT/last.txt") passed, $(tail -n 1 "$OUT/last.txt" | cut -c1-120)"
  else say "BAD  $what ($(clock))"; failed=1; show 200; echo "--- end of the output"; tail -n 30 "$OUT/last.txt" | cut -c1-400; fi
}
saves=(go test -v -count=1 -timeout=20m -run '^TestAddedDeclarationKeepsConfirmedCalls' ./$D/)
must_fail() {   # <what> <cases that must all be among the failing ones>...
  local what=$1 one missing=; shift
  if "${saves[@]}" >"$OUT/last.txt" 2>&1; then say "BAD  $what: the test passes ($(clock))"; failed=1; return; fi
  for one in "$@"; do grep -E '^ *--- FAIL' "$OUT/last.txt" | grep -qF "$one" || missing="$missing $one"; done
  if [ -z "$missing" ]; then say "ok   $what: the test fails, with $* ($(clock))"; else say "BAD  $what: these don't fail:$missing ($(clock))"; failed=1; fi
  show 60
}
mapfile -t files < <(git diff --name-only --diff-filter=d $BASE "$CHANGE" -- '*.go'); mapfile -t code < <(printf '%s\n' "${files[@]}" | grep -v _test.go)
back() { git checkout -q "$CHANGE" -- "${code[@]}" && git reset -q; [ -z "$(git status --porcelain)" ] || { say "BAD the folder isn't clean again"; failed=1; }; }
echo "change under test: $CHANGE on $BASE"; printf 'changed: %s\n' "${files[@]}"
F=$D/incremental_resolve.go
if [ "${PART:-1}" = 1 ]; then
passes "the new tests, once" "${saves[@]}"
variant() {   # <old text> <new text> <what> <cases>...
  python3 - "$F" "$1" "$2" <<'PY' || { say "BAD  $3: the text to change isn't there"; failed=1; return; }
import sys
f,a,b=sys.argv[1:]; s=open(f).read()
if s.count(a)!=1: sys.exit(1)
open(f,'w').write(s.replace(a,b))
PY
  git diff --stat; must_fail "${@:3}"; back
}
embedded=(the_same_where_nothing_names_the_type the_same_with_a_type_that_embeds_nothing_any_more the_same_where_another_file_declares_the_types "an_embedded_type's_own" "a_type's_that_is_embedded_next_to_a_deeper_one"
  "a_type's_that_the_save_embeds_next_to_a_deeper_one" "the_same_where_the_call_means_another_module's_method")
variant 'if bind != nil && bind.origin' 'if false && bind.origin' "without the change" another_type/batch another_type_in_another_file/batch another_type_that_another_file_declares/batch \
  called_twice_on_one_line,_in_another_module/batch called_twice_on_one_line,_in_another_module/file
variant 'at := place{bind, e.Line}' 'at := place{bind, len(counted)}' "with every reference counted" called_twice_on_one_line,_in_another_module/batch called_twice_on_one_line,_in_another_module/file
variant 'if references[bind] > bind.lines {' 'if references[bind] < 0 {' "without the exception for more references" called_in_the_same_function/batch
variant '	return promoted
' '	return promoted && false
' "without the exception for embedded types" "${embedded[@]/%//batch}" "${embedded[@]/%//file}"
variant '; !strings.HasSuffix(file, ".go") {' '; false && !strings.HasSuffix(file, ".go") {' "with other languages" OnlyInGo
variant 'if bind.target != nil && bind.target.Kind' 'if false && bind.target.Kind' "with functions of a package that give way to a member" "called_in_another_module,_by_the_name_of_an_embedded_type's_method/batch" "called_in_another_module,_by_the_name_of_an_embedded_type's_method/file"
variant 'return now != had' 'return now != had && false' "without the look at the import" imported_from_another_package/batch imported_from_another_package/file
variant 'if found[key] && !embeds[key] && !embedded[key.name] {' 'if found[key] && !embeds[key] {' "without the types that are embedded" "${embedded[4]}/batch" "${embedded[4]}/file" "${embedded[5]}/batch" "${embedded[5]}/file"
variant 'if e != nil && slices.Contains(kinds, e.Kind) {' 'if false && e != nil && slices.Contains(kinds, e.Kind) {' "without the types that the save embeds" "${embedded[5]}/batch" "${embedded[5]}/file"
variant 'if found[key] && !embeds[key] && !embedded[key.name] {' 'if found[key] && !embedded[key.name] {' "without the types that embed" "${embedded[0]}/batch" "${embedded[0]}/file" "${embedded[1]}/batch" "${embedded[1]}/file"
variant 'found[types[n.ID]] = true
				targets' 'targets' "without the types that another file declares" another_type_that_another_file_declares/batch
F=$D/indexer.go
variant '		addPromotedNames(idx.graph, idx.repoPrefix, addedNames, []reparsedFile{{graphPath, result.Nodes, result.Edges}})
' '' "a single file without the exception for embedded types" "${embedded[@]/%//file}"
exit $failed
fi
passes "the tests about reused links, 5 times" go test "${RACE[@]}" -v -count=5 -timeout=50m \
  -run 'AddedDeclaration|AddedName|AddedMethod|AddedType|Reuse|Reopen|PerSite|PriorPending|PriorBinding|MethodOwner|MemberLink' ./$D/
passes "it compiles" go build -trimpath -o "$OUT/gortex" ./cmd/gortex/
unformatted=$(gofmt -s -l "${files[@]}")
if [ -z "$unformatted" ]; then say "ok   gofmt"; else say "BAD  gofmt $unformatted"; gofmt -s -d $unformatted; failed=1; fi
passes "go vet" go vet ./$D/
for half in 1 2; do passes "go vet, half $half" go vet -tags "gortex_indexer_sharded,gortex_indexer_shard$half" ./$D/; done
  url=https://github.com/golangci/golangci-lint/releases/download/v2.14.0 tar=golangci-lint-2.14.0-linux-amd64.tar.gz
  (mkdir -p "$OUT/lint" && cd "$OUT/lint" && curl -sSfLO $url/$tar && curl -sSfLO $url/golangci-lint-2.14.0-checksums.txt &&
    grep " $tar\$" golangci-lint-2.14.0-checksums.txt | sha256sum -c - && tar xzf $tar --strip-components=1)
  passes "golangci-lint" "$OUT/lint/golangci-lint" run --timeout=20m ./$D/
exit $failed
