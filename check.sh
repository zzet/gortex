#!/bin/bash
# A call is there without its import, and a save adds the import: alone, or while the save before it still waits for its look-up. Compared with a new index of the same files.
# Python, TypeScript, C# and Java; asked on the release branch, with the change of #3015 for calls of the same name, and with a candidate that also covers a save which drops everything of its file.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
base=b4f7f96e3444a23d35b4d7255b944dfc4207737b
[ "$(git rev-parse HEAD~3)" = $base ] || { echo "RESULT BAD not two commits on the release branch"; exit 1; }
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
		name, file, note string
		files            map[string]string
		open, linked     string
	}{
		{"Python, from picked import pick", "use.py", "# a note\n",
			map[string]string{"picked.py": "def pick(url):\n    return url\n", "other.py": "def pick(url):\n    return url\n"},
			"\ndef use(url):\n    return pick(url)\n", "from picked import pick\n\ndef use(url):\n    return pick(url)\n"},
		{"Python, import tools for tools.grab", "use.py", "# a note\n",
			map[string]string{"tools.py": "def grab(url):\n    return url\n", "other.py": "def grab(url):\n    return url\n"},
			"\ndef use(url):\n    return tools.grab(url)\n", "import tools\n\ndef use(url):\n    return tools.grab(url)\n"},
		{"TypeScript, a named import", "use.ts", "// a note\n",
			map[string]string{"a.ts": "export function get(url: string) { return url; }\n", "b.ts": "export function get(url: string) { return url + 'b'; }\n"},
			"export function use(url: string) {\n  return get(url);\n}\n", "import { get } from './a';\nexport function use(url: string) {\n  return get(url);\n}\n"},
		{"TypeScript, a type by a named import", "use.ts", "// a note\n",
			map[string]string{"a.ts": "export class Thing { a = 1; }\n", "b.ts": "export class Thing { b = 1; }\n"},
			"export function use(x: Thing): Thing {\n  return new Thing();\n}\n", "import { Thing } from './a';\nexport function use(x: Thing): Thing {\n  return new Thing();\n}\n"},
		{"C#, a using for an extension method", "Caller.cs", "// a note\n",
			map[string]string{"W.cs": csVisCrate, "E1.cs": csVisExtA, "E2.cs": csVisExtB},
			"using W;\n" + caller, "using W;\nusing LibA;\n" + caller},
		{"Java, a static import", "Use.java", "// a note\n",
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
				f.park(t, q.file, q.note+q.open)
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
				f.park(t, q.file, q.note+q.linked)
				alone := f.logs.FilterField(zap.String("phase", "chunk_fallback_parse_apply")).Len() > 0
				if !f.idx.finishParkedCatchup() {
					t.Fatal("nothing was waiting")
				}
				files[q.file] = q.note + q.linked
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
mkdir -p "$HOME/edit"; cat > "$HOME/edit/candidate.py" <<'PYFILE'
# the third change as a candidate: a body that drops the evidence of its file also drops what an earlier body recorded for it
import sys
d=sys.argv[1]+'/'
def edit(name,*pairs):
    s=open(d+name).read()
    for a,b in pairs:
        assert s.count(a)==1,(name,s.count(a),a); s=s.replace(a,b)
    open(d+name,'w').write(s)
edit('resolver_scope.go',("// recordDeferredPriorBindings files one structural","""// reopenFiles drops what earlier bodies of these files recorded as open. A body
// whose references all have to be looked up again, for example because its
// imports changed, may not be kept from it by a body that it joined.
func (b *reparsePendingEnrichmentBatch) reopenFiles(files []string) {
	if b == nil {
		return
	}
	files = slices.DeleteFunc(files, func(file string) bool {
		_, recorded := b.deferredResolverFiles[file]
		return !recorded
	})
	if len(files) == 0 {
		return
	}
	b.deferredPriorPending = slices.DeleteFunc(b.deferredPriorPending, func(e *graph.Edge) bool {
		return e == nil || slices.Contains(files, e.FilePath)
	})
}

// recordDeferredPriorBindings files one structural"""))
edit('incremental_batch.go',("	markerBatch.reopenAddedNames(stagedFiles, addedNames)\n","	markerBatch.reopenAddedNames(stagedFiles, addedNames)\n	var reopened []string\n"),
("		pruneJSReuseForStage(stage.graphPath, stage.reuse, stage.priorNodes, extractionNodes(stage.result), extractionEdges(stage.result), nuxtCheck)\n","		if stage.reuse == nil {\n			reopened = append(reopened, stage.graphPath)\n		}\n		pruneJSReuseForStage(stage.graphPath, stage.reuse, stage.priorNodes, extractionNodes(stage.result), extractionEdges(stage.result), nuxtCheck)\n"),
("		stage.priorPending = pendingWithoutAddedNames(stage.priorPending, addedNames)\n	}\n","		stage.priorPending = pendingWithoutAddedNames(stage.priorPending, addedNames)\n	}\n	markerBatch.reopenFiles(reopened)\n"))
edit('indexer.go',("	pruneJSReuseForStage(graphPath, reuseIdx, priorNodes, result.Nodes, result.Edges, idx.nuxtBindingChecker())\n","	if reuseIdx == nil {\n		markerBatch.reopenFiles([]string{graphPath})\n	}\n	pruneJSReuseForStage(graphPath, reuseIdx, priorNodes, result.Nodes, result.Edges, idx.nuxtBindingChecker())\n"))
PYFILE
log=$(mktemp)
ask() {
  echo "== $1"
  go test -count=1 -v -timeout 30m -run '^TestImportQuestion$' ./internal/indexer > "$log" 2>&1; ended=$?
  grep -A3 '^ANSWER' "$log" | grep -v '^--$' | cut -c1-900
  echo "RESULT $1: $(grep -c '^ANSWER same' "$log") cases like a new index, $(grep -c '^ANSWER DIFFERENT' "$log") different, ended with $ended"
  [ $ended = 0 ] || grep -vE '^ANSWER|^   (before|saved|new index)|^=== |"level":' "$log" | cut -c1-400 | head -80
}
ask "with the change"
python3 -I "$HOME/edit/candidate.py" internal/indexer && gofmt -l internal/indexer; git diff --stat
ask "with the change and the candidate"
go test -count=1 -timeout 40m -run 'TestAddedDeclarationRebindsGuessedCall|TestJoinedBodyLooksUpTheNamesItDeclares|Reuse|Incremental|Save|Prior|Evidence|Deferred|Parked|Joined|Catchup|Body|Retry' ./internal/indexer > "$log" 2>&1; echo "RESULT tests beside the candidate: ended with $?; $(grep -E '^(ok|FAIL)' "$log" | head -3 | tr '\n' ';')"
grep -E -- '--- FAIL' "$log" | head -20; grep -A30 'Error Trace' "$log" | cut -c1-400 | head -120
for f in incremental_resolve.go incremental_batch.go indexer.go resolver_scope.go; do git show $base:internal/indexer/$f > internal/indexer/$f; done
ask "the release branch without any change"
