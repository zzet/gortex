#!/bin/bash
# The tests of a save that adds a declaration whose name the file also calls (#3015), with the second commit for saves that join a waiting one.
# Part 1: twice with the race detector, then the tests of saves beside them. Part 2: format, vet and linter, then without parts of the change, to see which cases fail.
# Then two questions that are only printed: does a joined save also lose links if it adds a using (C#) or changes an import (TypeScript)?
# Parts 3 and 4: the whole package with the race detector, in the two halves that CI uses.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
base=b4f7f96e3444a23d35b4d7255b944dfc4207737b
git log -2 --format='tested commit %H %s' HEAD^
[ "$(git rev-parse HEAD~3)" = $base ] || { echo "RESULT BAD not two commits on the release branch"; exit 1; }
tests='^(TestAddedDeclarationRebindsGuessedCall|TestJoinedBodyLooksUpTheNamesItDeclares)$'
race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
log=$(mktemp); bad=0
run() { # <name> <go test arguments...>
  local name=$1; shift
  if go test -v "$@" ./internal/indexer > "$log" 2>&1 && [ "$(grep -cE -- '^--- PASS: ' "$log")" -gt 0 ]; then
    echo "RESULT ok   $name: $(grep -cE -- '^--- PASS: ' "$log") tests with $(grep -cE -- '^ +--- PASS: ' "$log") cases passed; $(grep -E '^ok ' "$log")"
  else
    bad=1; echo "RESULT BAD  $name"
    grep -E -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$log" | sort | uniq -c | head -60
    grep -A60 'Error Trace' "$log" | cut -c1-600 | head -400
  fi
}
without() { # <what is left out> <cases that have to fail...>
  local what=$1; shift
  go test -count=1 -v -timeout 30m -run "$tests" ./internal/indexer > "$log" 2>&1
  echo "without $what:"; grep -E -- '^ +--- (FAIL|PASS): |\.go:[0-9]+:[0-9]+: ' "$log" | sort
  for t in "$@"; do
    if grep -qF -- "--- FAIL: $t " "$log"; then echo "RESULT ok   without $what this fails: $t"; else echo "RESULT BAD  without $what this still passes: $t"; bad=1; fi
  done
}
J=TestJoinedBodyLooksUpTheNamesItDeclares/applied_from_a_second_read_
A=TestAddedDeclarationRebindsGuessedCall/python_module_next_to_an_open_call
case $PART in
1)
  run "the changed tests, twice" "${race[@]}" -count=2 -timeout 40m -run "$tests"
  grep -E -- '^ +--- PASS: ' "$log" | sort | uniq -c
  run "beside them" "${race[@]}" -count=1 -timeout 40m -run 'Reuse|Incremental|Save|Prior|Python|Evidence|Deferred|Parked|Joined|Catchup|Body|Retry';;
2)
  unformatted=$(gofmt -l internal/indexer); if [ -z "$unformatted" ]; then echo "RESULT ok   format"; else echo "RESULT BAD  format: $unformatted"; bad=1; fi
  for n in 1 2; do if go vet -tags "gortex_indexer_sharded gortex_indexer_shard$n" ./internal/indexer; then echo "RESULT ok   vet, half $n"; else echo "RESULT BAD  vet, half $n"; bad=1; fi; done
  if go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 2>/dev/null && GOMEMLIMIT=6GiB "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m ./internal/indexer/...; then echo "RESULT ok   linter"; else echo "RESULT BAD  linter"; bad=1; fi
  cat > internal/indexer/joined_question_test.go <<'GOFILE'
package indexer

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser/languages"
)

func TestJoinedQuestion(t *testing.T) {
	const (
		cs = "namespace App\n{\n    public class Use\n    {\n        public void Run(string s)\n        {\n            s.Shout();\n        }\n    }\n}\n"
		ts = "export function use(s: any, url: string) {\n  s.get(url);\n  return get(url);\n}\n"
	)
	for _, q := range []struct {
		name, file          string
		files               map[string]string
		start, first, final string
	}{
		{"C#, the second save adds a using", "Use.cs", map[string]string{"Ext.cs": "namespace Ext\n{\n    public static class Words\n    {\n        public static string Shout(this string s) { return s; }\n    }\n}\n"},
			cs, "// a note\n" + cs, "using Ext;\n" + cs},
		{"TypeScript, the second save changes an import", "use.ts", map[string]string{"a.ts": "export function get(url: string) { return url; }\n", "b.ts": "export function get(url: string) { return url + 'b'; }\n"},
			"import { get } from './a';\n" + ts, "// a note\nimport { get } from './a';\n" + ts, "import { get } from './b';\n// a note\n" + ts},
	} {
		for _, joined := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, joined %t", q.name, joined), func(t *testing.T) {
				registry := newTestRegistry()
				registry.Register(languages.NewCSharpExtractor())
				registry.Register(languages.NewTypeScriptExtractor())
				q.files[q.file] = q.start
				f := newCatchupCarryFixtureFor(t, registry, q.files)
				f.park(t, q.file, q.first)
				if !joined {
					require.True(t, f.idx.finishParkedCatchup())
				}
				f.park(t, q.file, q.final)
				require.True(t, f.idx.finishParkedCatchup())
				q.files[q.file] = q.final
				require.Equal(t, catchupEdges(newCatchupCarryFixtureFor(t, registry, q.files).store), catchupEdges(f.store))
			})
		}
	}
}
GOFILE
  gofmt -l internal/indexer/joined_question_test.go
  go test -count=1 -v -timeout 30m -run '^TestJoinedQuestion$' ./internal/indexer > "$log" 2>&1
  echo "questions:"; grep -E -- '^ +--- (FAIL|PASS): |\.go:[0-9]+:[0-9]+: ' "$log"; grep -A40 'Error Trace' "$log" | cut -c1-500 | head -160
  rm internal/indexer/joined_question_test.go
  sed -i 's/^\tmarkerBatch.reopenAddedNames(stagedFiles, addedNames)$/\t_ = stagedFiles/' internal/indexer/incremental_batch.go
  [ "$(git diff --numstat internal/indexer/incremental_batch.go | cut -f1)" = 1 ] || { echo "RESULT BAD  the line in the batch wasn't found"; bad=1; }
  without "the second commit's line in the batch" "${J}false"
  git checkout -q internal/indexer/incremental_batch.go
  sed -i '/^\tmarkerBatch.reopenAddedNames(\[\]string{graphPath}, addedNames)$/d' internal/indexer/indexer.go
  [ "$(git diff --numstat internal/indexer/indexer.go | cut -f2)" = 1 ] || { echo "RESULT BAD  the line for one file wasn't found"; bad=1; }
  without "the second commit's line for one file" "${J}true"
  for f in incremental_resolve.go incremental_batch.go indexer.go resolver_scope.go; do git show $base:internal/indexer/$f > internal/indexer/$f; done
  without "the whole change" $A/batch $A/file "${J}false" "${J}true"
  grep -A60 'Error Trace' "$log" | cut -c1-600 | head -300;;
3|4)
  if TEST_RACE=true go run ./scripts/ci-test --partition indexer:$((PART - 2))/2 > "$log" 2>&1; then echo "RESULT ok   package, half $((PART - 2)): $(grep -E '^ok ' "$log" | tr '\n' ';')"
  else bad=1; echo "RESULT BAD  package, half $((PART - 2))"; grep -E -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$log" | sort | uniq -c | head -60; grep -A40 'Error Trace' "$log" | cut -c1-500 | head -300; fi
  grep -vE -- '^(=== |--- PASS|\s+--- PASS|ok |PASS)' "$log" | tail -15 | cut -c1-300;;
esac
exit $bad
