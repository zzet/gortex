#!/usr/bin/env bash
# Calls of Python classes: whole packages in parts 1 to 4. Part 5 takes each
# fix away again and expects that its own tests notice it.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
export GORTEX_TEST_DEEP=0
log=$(mktemp)
if [ "$PART" = 5 ]; then
	cat > away.py <<'PY'
import sys
cases = {
    "2809": [("internal/resolver/python_init_calls.go", "\tif len(candidateCalls) == 0 {\n\t\treturn synthesized", "\tif len(candidateCalls) >= 0 {\n\t\treturn synthesized")],
    "decorator": [("internal/resolver/python_init_calls.go", "n.Meta[\"kind\"] != \"annotation\"", "n.Meta[\"kind\"] != \"none\"")],
    "function": [("internal/resolver/python_init_calls.go", "if c.Kind == graph.KindFunction || isPythonClassNode(c)", "if isPythonClassNode(c)")],
    "save": [("internal/indexer/incremental_derived.go", "\t\t\tg, merged.structuralFiles, selection,\n", "\t\t\tg, nil, selection,\n")],
    "reuse": [("internal/indexer/incremental_resolve.go", "!resolver.IsSynthesizedBy(e, resolver.SynthPythonInit) && ", "")],
    "module": [("internal/resolver/python_init_calls.go", "!pyRelStemMatchesFile(c.FilePath, stem)", "stem == \"\"")],
    "import": [("internal/indexer/incremental_resolve.go", "pythonModule:     stringMeta(e.Meta, \"py_relative_import\")", "pythonModule:     \"\"")],
}
for path, old, new in cases[sys.argv[1]]:
    text = open(path).read()
    assert text.count(old) == 1, (path, old, text.count(old))
    open(path, "w").write(text.replace(old, new))
PY
	bad=0
	try() {
		number=$1 names=$2
		shift 2
		git checkout -q -- cmd internal
		go test -trimpath -count=1 -timeout 20m -run "$names" "$@" > "$log" 2>&1
		with=$?
		"$(command -v python3 || command -v python)" away.py "$number" || { echo "RESULT BAD  $number: the place to change was not found"; bad=1; return; }
		go test -trimpath -count=1 -timeout 20m -run "$names" "$@" > "$log.away" 2>&1
		without=$?
		failed=$(grep -oE -- '^--- FAIL: [^ ]+' "$log.away" | sort -u | cut -c11- | tr '\n' ' ')
		if [ $with = 0 ] && [ $without != 0 ] && [ -n "$failed" ]; then
			echo "RESULT ok   $number: green with the fix, red without it: $failed"
		else
			bad=1
			echo "RESULT BAD  $number: exit $with with the fix, $without without it: $failed"
			grep -vE '"level":"(debug|info)"' "$log" | grep -vE '^(ok|=== )' | tail -n 60
			grep -E 'build failed|vet:|^#' "$log.away" | head
		fi
	}
	try 2809 'TestResolvePythonInitCalls|TestGetUntestedSymbols_Python' ./internal/resolver ./internal/mcp
	try decorator 'TestPythonDecoratorCallKeepsItsFunction' ./internal/resolver
	try function 'TestPythonImportedFunctionKeepsItsCall' ./internal/resolver
	try save 'TestPythonSaveKeepsCallsOfInit' ./internal/indexer
	try reuse 'TestPythonSaveKeepsCallsOfInit|TestPythonSavesDoNotMixInitCalls' ./internal/indexer
	try module 'TestPythonCallOfAClassTheFileDidNotImport' ./internal/indexer
	try import 'TestPythonSavesDoNotMixInitCalls' ./internal/indexer
	exit $bad
fi
groups=(indexer:1/2 indexer:2/2 other mcp)
group=${groups[$((PART - 1))]}
if [ "$group" = other ]; then
	[ "${RUNNER_OS:-}" = Windows ] && race= || race=-race
	go test -trimpath $race -timeout 40m ./internal/resolver/... ./internal/graph ./internal/parser/... ./internal/agents/... ./cmd/gortex > "$log" 2>&1
	code=$?
	passed="$(grep -c '^ok' "$log") packages"
else
	[ "${RUNNER_OS:-}" = Windows ] && race=false || race=true
	TEST_RACE=$race go run ./scripts/ci-test --partition "$group" > "$log" 2>&1
	code=$?
	passed=$(grep -oE 'tests?[ :=]+[0-9]+|[0-9]+ tests?' "$log" | tail -n 1)
	tail -n 4 "$log"
fi
echo "== failed tests, with the lines before them"
grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -B 40 -A 6 -E -- '--- FAIL|^FAIL|panic:|DATA RACE|build failed' | tail -n 600
if [ "$code" = 0 ]; then
	echo "RESULT ok   $group: exit 0, $passed"
else
	echo "RESULT BAD  $group: exit $code, $passed, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"
	exit 1
fi
