#!/bin/bash
# The tests of a save that adds a declaration whose name the file also calls (#3015), and of saves that join a waiting one, in two states: with three commits (parts 1 to 4) and with the first two (parts 5 and 6).
# Part 1: the changed tests twice with the race detector, then the tests of saves beside them; at the end a question whose answers are only printed: does a save that adds an import link the call as a new index does?
# Part 2: format, vet and linter, then without parts of the change, to see which cases fail. Parts 3 and 4: the whole package with the race detector, in the two halves that CI uses.
# Parts 5 and 6: the state with two commits: format, vet, linter and counter-checks beside half 1; its changed tests twice beside half 2.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
base=b4f7f96e3444a23d35b4d7255b944dfc4207737b
git log -3 --format='tested commit %H %s' HEAD^
[ "$(git rev-parse HEAD~4)" = $base ] || { echo "RESULT BAD not three commits on the release branch"; exit 1; }
tests='^(TestAddedDeclarationRebindsGuessedCall|TestJoinedBodyLooksUpWhatItReopens|TestJoinedBodyKeepsConfirmedLinks|TestJoinedBodyLooksUpTheNamesItDeclares)$'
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
J=TestJoinedBodyLooksUpWhatItReopens/python_name_declared,_applied_from_a_second_read_
C=TestJoinedBodyLooksUpWhatItReopens/csharp_using_added,_applied_from_a_second_read_
N=TestJoinedBodyLooksUpTheNamesItDeclares/applied_from_a_second_read_
K=TestJoinedBodyKeepsConfirmedLinks/applied_from_a_second_read_
A=TestAddedDeclarationRebindsGuessedCall/python_module_next_to_an_open_call
static() {
  unformatted=$(gofmt -l internal/indexer); if [ -z "$unformatted" ]; then echo "RESULT ok   format"; else echo "RESULT BAD  format: $unformatted"; bad=1; fi
  for n in 1 2; do if go vet -tags "gortex_indexer_sharded gortex_indexer_shard$n" ./internal/indexer; then echo "RESULT ok   vet, half $n"; else echo "RESULT BAD  vet, half $n"; bad=1; fi; done
  if go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 2>/dev/null && GOMEMLIMIT=6GiB "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m ./internal/indexer/...; then echo "RESULT ok   linter"; else echo "RESULT BAD  linter"; bad=1; fi
}
half() {
  if TEST_RACE=true go run ./scripts/ci-test --partition indexer:$1/2 > "$log" 2>&1; then echo "RESULT ok   package, half $1: $(grep -E '^ok ' "$log" | tr '\n' ';')"
  else bad=1; echo "RESULT BAD  package, half $1"; grep -E -- '--- FAIL|^FAIL|^panic|DATA RACE|\.go:[0-9]+:[0-9]+: ' "$log" | sort | uniq -c | head -60; grep -A40 'Error Trace' "$log" | cut -c1-500 | head -300; fi
  grep -vE -- '^(=== |--- PASS|\s+--- PASS|ok |PASS)' "$log" | tail -15 | cut -c1-300
}
second_state() {
  git worktree add -q --detach "$HOME/two" HEAD~2 && cd "$HOME/two" || exit 2
  git log -1 --format='state with two commits: %H %s'
}
case $PART in
1)
  run "the changed tests, twice" "${race[@]}" -count=2 -timeout 40m -run "$tests"
  grep -E -- '^ +--- PASS: ' "$log" | sort | uniq -c
  run "beside them" "${race[@]}" -count=1 -timeout 40m -run 'Reuse|Incremental|Save|Prior|Python|Evidence|Deferred|Parked|Joined|Catchup|Body|Retry'
  cat > internal/indexer/import_question_test.go <<'GOFILE'
package indexer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A call is there without its import, and a save adds the import: alone, or while the save before it still waits for its look-up.
func TestImportQuestion(t *testing.T) {
	extractors := map[string]func() parser.Extractor{
		".py":   func() parser.Extractor { return languages.NewPythonExtractor() },
		".ts":   func() parser.Extractor { return languages.NewTypeScriptExtractor() },
		".cs":   func() parser.Extractor { return languages.NewCSharpExtractor() },
		".java": func() parser.Extractor { return languages.NewJavaExtractor() },
	}
	const (
		caller = "namespace App {\n    public class R {\n        public void M() {\n            Crate c = new Crate();\n            c.Foo();\n        }\n    }\n}\n"
		words  = "\n\npublic class Words {\n    public static String loud(String s) { return s; }\n}\n"
	)
	for _, q := range []struct {
		name, file, note, step string
		files                  map[string]string
		open, linked           string
	}{
		{"Python, from picked import pick", "use.py", "# a note\n", "    print(url)\n    return",
			map[string]string{"picked.py": "def pick(url):\n    return url\n", "other.py": "def pick(url):\n    return url\n"},
			"\ndef use(url):\n    return pick(url)\n", "from picked import pick\n\ndef use(url):\n    return pick(url)\n"},
		{"Python, import tools for tools.grab", "use.py", "# a note\n", "    print(url)\n    return",
			map[string]string{"tools.py": "def grab(url):\n    return url\n", "other.py": "def grab(url):\n    return url\n"},
			"\ndef use(url):\n    return tools.grab(url)\n", "import tools\n\ndef use(url):\n    return tools.grab(url)\n"},
		{"TypeScript, a named import", "use.ts", "// a note\n", "  url.trim();\n  return",
			map[string]string{"a.ts": "export function get(url: string) { return url; }\n", "b.ts": "export function get(url: string) { return url + 'b'; }\n"},
			"export function use(url: string) {\n  return get(url);\n}\n", "import { get } from './a';\nexport function use(url: string) {\n  return get(url);\n}\n"},
		{"TypeScript, a type by a named import", "use.ts", "// a note\n", "  x.trim();\n  return",
			map[string]string{"a.ts": "export class Thing { a = 1; }\n", "b.ts": "export class Thing { b = 1; }\n"},
			"export function use(x: Thing): Thing {\n  return new Thing();\n}\n", "import { Thing } from './a';\nexport function use(x: Thing): Thing {\n  return new Thing();\n}\n"},
		{"C#, a using for an extension method", "Caller.cs", "// a note\n", "            c.Count();\n            c.Foo",
			map[string]string{"W.cs": csVisCrate, "E1.cs": csVisExtA, "E2.cs": csVisExtB},
			"using W;\n" + caller, "using W;\nusing LibA;\n" + caller},
		{"Java, a static import", "Use.java", "// a note\n", "        s.trim();\n        return",
			map[string]string{"ext/Words.java": "package ext;" + words, "other/Words.java": "package other;" + words},
			"public class Use {\n    static String run(String s) {\n        return loud(s);\n    }\n}\n", "import static ext.Words.loud;\npublic class Use {\n    static String run(String s) {\n        return loud(s);\n    }\n}\n"},
	} {
		for _, way := range []string{"separate", "joined", "separate, second read", "joined, second read"} {
			t.Run(q.name+", "+way, func(t *testing.T) {
				registry := newTestRegistry()
				for _, extractor := range extractors {
					registry.Register(extractor())
				}
				files := map[string]string{q.file: q.open}
				for name, text := range q.files {
					if dir := filepath.Dir(name); dir != "." {
						name = strings.ReplaceAll(name, "/", "_") // the fixture makes no folders
					}
					files[name] = text
				}
				f := newCatchupCarryFixtureFor(t, registry, files)
				own := func(edges []string) string {
					var out []string
					for _, e := range edges {
						if strings.HasPrefix(e, "repo/"+q.file) {
							out = append(out, e[:strings.LastIndex(e, " @")])
						}
					}
					return strings.Join(out, "; ")
				}
				before := own(catchupEdges(f.store))
				after := q.step[strings.LastIndex(q.step, "\n")+1:]
				change := func(text string) string { return q.note + strings.Replace(text, after, q.step, 1) }
				f.park(t, q.file, change(q.open))
				if strings.HasPrefix(way, "separate") && !f.idx.finishParkedCatchup() {
					t.Fatal("nothing was waiting")
				}
				if strings.HasSuffix(way, "read") {
					extractor := extractors[filepath.Ext(q.file)]()
					saver := &savingExtractor{Extractor: extractor, trigger: q.file, path: filepath.Join(f.root, q.file), line: q.note}
					saver.armed.Store(true)
					f.idx.registry.Register(saver)
					defer f.idx.registry.Register(extractor)
				}
				f.logs.TakeAll()
				f.park(t, q.file, change(q.linked))
				alone := f.logs.FilterField(zap.String("phase", "chunk_fallback_parse_apply")).Len() > 0
				if !f.idx.finishParkedCatchup() {
					t.Fatal("nothing was waiting")
				}
				files[q.file] = change(q.linked)
				got, want := own(catchupEdges(f.store)), own(catchupEdges(newCatchupCarryFixtureFor(t, registry, files).store))
				word := "same"
				if got != want {
					word = "DIFFERENT"
				}
				fmt.Printf("ANSWER %s | %s, %s, read alone %t\n   before    %s\n   saved     %s\n   new index %s\n", word, q.name, way, alone, before, got, want)
			})
		}
	}
}
GOFILE
  ask() {
    go test -count=1 -v -timeout 30m -run '^TestImportQuestion$' ./internal/indexer > "$log" 2>&1; local ended=$?
    grep -A3 '^ANSWER' "$log" | grep -v '^--$' | cut -c1-900
    echo "RESULT question, $1: $(grep -c '^ANSWER same' "$log") cases like a new index, $(grep -c '^ANSWER DIFFERENT' "$log") different, ended with $ended"
    [ $ended = 0 ] || grep -vE '^ANSWER|^   (before|saved|new index)|^=== |"level":' "$log" | cut -c1-400 | head -60
  }
  ask "three commits"
  for f in incremental_batch.go indexer.go resolver_scope.go; do git show HEAD~2:internal/indexer/$f > internal/indexer/$f; done
  ask "two commits"
  for f in incremental_resolve.go incremental_batch.go indexer.go resolver_scope.go; do git show $base:internal/indexer/$f > internal/indexer/$f; done
  ask "the release branch without the change";;
2)
  static
  sed -i 's/^\tmarkerBatch.reopenAddedNames(stagedFiles, addedNames)$/\t_ = stagedFiles/' internal/indexer/incremental_batch.go
  [ "$(git diff --numstat internal/indexer/incremental_batch.go | cut -f1)" = 1 ] || { echo "RESULT BAD  the line in the batch wasn't found"; bad=1; }
  without "the second commit's line in the batch" "${J}false"
  git checkout -q internal/indexer/incremental_batch.go
  sed -i '/^\tmarkerBatch.reopenAddedNames(\[\]string{graphPath}, addedNames)$/d' internal/indexer/indexer.go
  [ "$(git diff --numstat internal/indexer/indexer.go | cut -f2)" = 1 ] || { echo "RESULT BAD  the line for one file wasn't found"; bad=1; }
  without "the second commit's line for one file" "${J}true"
  git checkout -q internal/indexer/indexer.go
  sed -i '/^\tmarkerBatch.reopenFiles(reopened)$/d; s/^\tvar reopened \[\]string$/\tvar reopened []string; defer func() { _ = reopened }()/' internal/indexer/incremental_batch.go
  [ "$(git diff --numstat internal/indexer/incremental_batch.go | cut -f1,2 | tr '\t' ' ')" = "1 2" ] || { echo "RESULT BAD  the third commit's lines in the batch weren't found"; bad=1; }
  without "the third commit's line in the batch" "${C}false"
  git checkout -q internal/indexer/incremental_batch.go
  sed -i 's/^\t\tmarkerBatch.reopenFiles(\[\]string{graphPath})$/\t\t_ = graphPath/' internal/indexer/indexer.go
  [ "$(git diff --numstat internal/indexer/indexer.go | cut -f1)" = 1 ] || { echo "RESULT BAD  the third commit's line for one file wasn't found"; bad=1; }
  without "the third commit's line for one file" "${C}true"
  git checkout -q internal/indexer/indexer.go
  sed -i 's/^\t\tif stage.reuse == nil {$/\t\tstage.reuse = nil\n&/' internal/indexer/incremental_batch.go
  without "any reuse in the batch" "${K}false"
  for f in incremental_batch.go indexer.go resolver_scope.go; do git show HEAD~2:internal/indexer/$f > internal/indexer/$f; done
  without "the third commit" "${C}false" "${C}true"
  grep -A40 'Error Trace' "$log" | cut -c1-600 | head -120
  for f in incremental_resolve.go incremental_batch.go indexer.go resolver_scope.go; do git show $base:internal/indexer/$f > internal/indexer/$f; done
  without "the whole change" $A/batch $A/file "${J}false" "${J}true" "${C}false" "${C}true"
  grep -A60 'Error Trace' "$log" | cut -c1-600 | head -300;;
3|4) half $((PART - 2));;
5)
  second_state; static
  sed -i 's/^\tmarkerBatch.reopenAddedNames(stagedFiles, addedNames)$/\t_ = stagedFiles/' internal/indexer/incremental_batch.go
  without "the line in the batch, two commits" "${N}false"
  git checkout -q internal/indexer/incremental_batch.go
  sed -i '/^\tmarkerBatch.reopenAddedNames(\[\]string{graphPath}, addedNames)$/d' internal/indexer/indexer.go
  without "the line for one file, two commits" "${N}true"
  git checkout -q internal/indexer/indexer.go; git status --short | head -3
  half 1;;
6)
  second_state
  run "the changed tests, twice, two commits" "${race[@]}" -count=2 -timeout 40m -run "$tests"
  half 2;;
esac
exit $bad
