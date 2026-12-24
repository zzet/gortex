#!/bin/bash
# One commit: symbols of one kind and name are compared in one order, before and after a save. The store lists a file's symbols by ID and a parse
# in source order, so a file could look changed when it was only read again, and the calls of that name in other files were bound again.
# Part 1: format, vet and lint; the tests three times with the race detector; the tests with the order taken out, and sorted by line alone;
# and two methods of one name that exchange their parameters, on v0.64.14.
# Part 2 and 3: all tests of the package, one half each, race detector on, as in CI.
set -uo pipefail
PART=${PART:-1}
new=$(git rev-parse HEAD^); before=$(git rev-parse HEAD^^)
for c in "$before" "$new"; do git log -1 --format='%h %s' "$c"; done
W=$RUNNER_TEMP/w; mkdir -p "$W/tmp"; export TMPDIR=$W/tmp
git worktree add -q --detach "$W/src" "$new" && cd "$W/src" || exit 1
RACE=(-race -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false')
T='^(TestAddingAFunctionChangesNoOtherShape|TestChangedResultsReachTheCallers|TestMethodsOfOneNameAreComparedByTheirClass|TestVisibilityOfOneNameDoesNotDependOnTheOrderGiven|TestResultShapeIgnoresWhichRepeatedResultIsStored|TestEditDeltaDependents.*|TestEditDeltaKeepsTheOverridesRowOfAnotherFile|TestUnchangedRereadJoinsNoCaller|TestPerSave.*|TestDerivedRowsSurviveJoinedSaves|TestAffectedBy.*)$'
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
build new "${RACE[@]}" && run "with the change, race detector" new 3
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
without "the order" affected_by.go 's/\tslices\.SortStableFunc\(out, func\(a, b \*graph\.Node\) int \{\n(.*?)\n\t\}\)\n/\t_ = func(a, b *graph.Node) int {\n$1\n\t}\n\t_ = slices.Clone[[]int]\n/s' '/types\.go' '/types\.ts' 'Writer_first/parameters_exchanged' 'TestVisibilityOfOneNameDoesNotDependOnTheOrderGiven' 'TestUnchangedRereadJoinsNoCaller' 'TestEditDeltaDependentsRoundJoinsNoCaller'
without "the type in the order, so by line alone" affected_by.go 's/cmp\.Compare\(ownerInID\(a\), ownerInID\(b\)\), //; s/(\/\/ ownerInID cuts)/var _ = ownerInID\n\n$1/' 'Writer_first/names_exchanged' 'Reader_first/names_exchanged' 'places_exchanged'
for h in 1 2; do
  go vet -tags "gortex_indexer_sharded gortex_indexer_shard$h" ./internal/indexer > "$W/vet.txt" 2>&1 && echo "RESULT ok   go vet, half $h" || { echo "RESULT BAD go vet, half $h"; grep -v 'tree-sitter\|TOKEN_COUNT\|note:\|^ *|\|In file included\|^ *[0-9]* |' "$W/vet.txt" | head -60; }
done
GOBIN=$W go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 || echo "RESULT BAD no lint program"
GOMEMLIMIT=9GiB "$W/golangci-lint" run --timeout=20m --new-from-rev "$before" ./internal/indexer/ && echo "RESULT ok   lint" || echo "RESULT BAD lint"
# Both versions, asked the same: which names does a save report as changed if two methods of one name exchange their parameters?
cat > "$W/zz_exchanged_test.go" <<'GO'
package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
)

func TestZZExchangedParameters(t *testing.T) {
	class := func(name, parameters string) string {
		return "export class " + name + " {\n  close(" + parameters + "): void {}\n}\n"
	}
	for _, names := range [][2]string{{"Writer", "Reader"}, {"Reader", "Writer"}} {
		dir := t.TempDir()
		path := filepath.Join(dir, "types.ts")
		require.NoError(t, os.WriteFile(path, []byte(class(names[0], "force: boolean")+class(names[1], "")), 0o600))
		idx := New(builderOpenStore(t, names[0]), goTSRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("repo")
		_, err := idx.Index(dir)
		require.NoError(t, err)
		saves, changed := 0, []string{}
		idx.affectedByDeltaHook = func(_ string, keys []string) {
			saves++
			for _, key := range keys {
				changed = append(changed, stableSymbolKeyName(key))
			}
		}
		bumpMtime(t, path, class(names[0], "")+class(names[1], "force: boolean")+"export function added(): void {}\n")
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		idx.Close()
		fmt.Printf("EXCHANGED %s stands first: %d comparisons, changed names %q\n", names[0], saves, changed)
	}
}
GO
for v in v0.64.14 "$before" "$new"; do
  git worktree add -q --detach "$W/v" "$v" && cp "$W/zz_exchanged_test.go" "$W/v/internal/indexer/" && (cd "$W/v" && echo "== $(git log -1 --format='%h %s')" && go test -count=1 -run '^TestZZExchangedParameters$' ./internal/indexer 2>&1 | grep -v 'tree-sitter\|TOKEN_COUNT\|note:\|^ *|\|In file included\|^ *[0-9]* |' | grep -v '^{' | tail -30)
  git worktree remove --force "$W/v"
done
exit 0
fi

half=indexer:$((PART - 1))/2
begin=$SECONDS; TEST_RACE=true go run ./scripts/ci-test --partition $half > "$W/suite.txt" 2>&1; rc=$?
echo "RESULT $([ $rc = 0 ] && echo 'ok  ' || echo 'BAD ') tests $half with the race detector, exit $rc, $((SECONDS - begin)) s, failed before a rerun: $(grep -cE '^ *--- FAIL' "$W/suite.txt")"
grep -E '^ *--- FAIL' "$W/suite.txt" | sort | uniq -c
grep -E -B60 -A20 '^ *--- FAIL|DATA RACE|^panic:' "$W/suite.txt" | cut -c1-1500 | head -900
tail -3 "$W/suite.txt"
exit 0
