#!/usr/bin/env bash
# Parts 1 to 3: the packages that use the changed code. Part 4: one question about TypeScript, no verdict on the commit.
if [ "$PART" = 4 ]; then
# One question, no verdict on the commit: a variable at the top of a file gets its value from a function, and a commit changes that function's
# result type. Does a call on the variable, in a function of the same file, keep its link to the old type's method?
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
cat > internal/indexer/probe_file_variable_test.go <<'EOF'
package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/semantic/tstypes"
)

func TestProbeFileVariable(t *testing.T) {
	tree := map[string]string{
		"worker.ts": "export class Worker {\n  start(): void {}\n}\n",
		"other.ts":  "export class Other {\n  start(): void {}\n}\n",
		"make.ts":   "import { Worker } from './worker';\nimport { Other } from './other';\n\nexport function make(): Worker {\n  return new Worker();\n}\n\nexport function spare(): Other {\n  return new Other();\n}\n",
		"run.ts":    "import { make } from './make';\n\nconst w = make();\n\nexport function outside(): void {\n  w.start();\n}\n\nexport function inside(): void {\n  const v = make();\n  v.start();\n}\n",
	}
	change := map[string]string{"make.ts": "import { Worker } from './worker';\nimport { Other } from './other';\n\nexport function make(): Other {\n  return new Other();\n}\n\nexport function spare(): Other {\n  return new Other();\n}\n"}
	const run = builderRepoPrefix + "/run.ts"
	below, above, report := builderTypedRun(t, tstypes.TypeScriptSpec(), tree, change, run, run+"::w", run+"::outside", run+"::inside")
	for _, x := range below {
		t.Logf("PROBE before the commit: %s", x)
	}
	for _, x := range above {
		t.Logf("PROBE after the commit:  %s", x)
	}
	t.Logf("PROBE functions with another result type: %v", report.closureRetyped)
}
EOF
go test -count=1 -v -run '^TestProbeFileVariable$' ./internal/indexer > probe.txt 2>&1; code=$?
grep -E 'PROBE|FAIL|panic|undefined|error' probe.txt | cut -c1-300 | head -40
[ "$code" = 0 ] && grep -q 'PROBE before' probe.txt && echo "RESULT ok   the question was asked" || { echo "RESULT BAD  no answer, exit $code"; tail -20 probe.txt | cut -c1-300; exit 1; }
exit 0
fi
# The tests of a small change in the build of commit layers: the packages that use it, with the runner and the settings of a pull request.
# Part 1 formats, lints and checks that the new test fails when the condition is wrong.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
groups=(indexer:1/2 indexer:2/2 mcp)
group=${groups[$((PART - 1))]}
log=$(mktemp); bad=0; pkg=internal/indexer; file=$pkg/builder_generation.go
export TEST_RACE=true GORTEX_TEST_DEEP=1
[ "${RUNNER_OS:-}" = Windows ] && export TEST_RACE=false TEST_WINDOWS=true
if [ "$group" = own ]; then
	echo "== $(date -u +%T) compile, format and counter-checks"
	go vet ./$pkg && echo "RESULT ok   the package and its tests compile" || { echo "RESULT BAD  the package does not compile"; exit 1; }
	go test -count=1 -run '^(TestProviderBindingEndsWithTheResultTypeItRestsOn|TestResultTypesAreComparedPerDeclaration)$' ./$pkg > own.txt 2>&1 && echo "RESULT ok   the new test passes" || { echo "RESULT BAD  the new tests fail, so the counter-checks would prove nothing"; grep -E -A 4 -- '--- FAIL|_test.go:' own.txt | cut -c1-600 | tail -90; exit 1; }
	counter() { # <label> <sed expression> <the case that has to fail>
		cp "$file" kept.go.txt
		sed -i.bak -e "$2" "$file"; rm -f "$file.bak"
		if cmp -s "$file" kept.go.txt; then echo "RESULT BAD  $1: nothing was changed"; bad=1
		elif go test -count=1 -run '^(TestProviderBindingEndsWithTheResultTypeItRestsOn|TestResultTypesAreComparedPerDeclaration)$' ./$pkg > counter.txt 2>&1; then echo "RESULT BAD  $1: the test still passes"; bad=1
		elif grep -qF -- "--- FAIL: $3 (" counter.txt; then echo "RESULT ok   $1: $3 fails, as it should"
		else echo "RESULT BAD  $1: $3 does not fail, but something else does"; bad=1; fi
		grep -E -- '--- FAIL|got |want ' counter.txt | head -14 | cut -c1-260
		cp kept.go.txt "$file"
	}
	counter "links through a changed result type are taken over again" 's/return uses && used != below.To/return uses \&\& used != below.To \&\& false/' 'TestProviderBindingEndsWithTheResultTypeItRestsOn/result_type_of_the_called_function'
	counter "the call of the changed function itself goes too" 's/used, uses := callers/_, uses := callers/; s/return uses && used != below.To/return uses/' 'TestProviderBindingEndsWithTheResultTypeItRestsOn/result_type_of_the_called_function'
	file=$pkg/builder_semantic_delta.go
	counter "every changed declaration counts, not only another result type" 's/if fileEvidence.results.moved(node.ID, results) {/if len(results.byID) > 0 {/' 'TestProviderBindingEndsWithTheResultTypeItRestsOn/parameter_of_the_called_function'
	counter "the written type is not looked at" 's/if r.written != "" && other.written != "" {/if false {/' 'TestResultTypesAreComparedPerDeclaration/PHP,_another_parameter_beside_an_imported_alias'
	counter "overloads are not looked at together" 's/return t.returning(before) < below.returning(before)/return true/' 'TestProviderBindingEndsWithTheResultTypeItRestsOn/an_overload_above_the_called_function'
	counter "a result type that is only written down counts" 's/!known || !declared ||/!known ||/; s/^	declared := .*/	_ = 0/' 'TestResultTypesAreComparedPerDeclaration/Python,_a_result_type_that_was_not_declared_before'
	counter "a type parameter keeps its owner" 's/found {$/found \&\& false {/' 'TestResultTypesAreComparedPerDeclaration/Go,_another_parameter_beside_a_type_parameter'
	go test -count=1 -run 'Provider|ResultType|Semantic|Closure|Builder|Commit|Barrel|Context|Separat|Withdraw' ./$pkg > near.txt 2>&1 && echo "RESULT ok   the tests around it" || { echo "RESULT BAD  the tests around it"; grep -B 30 -A 6 -- '--- FAIL' near.txt | tail -200; bad=1; }
	if [ "${RUNNER_OS:-}" != Windows ]; then
		d=$(git diff --name-only --diff-filter=AM HEAD^^ HEAD^ -- '*.go' | xargs gofmt -s -d); echo "$d"; [ -z "$d" ] && echo "RESULT ok   gofmt" || { echo "RESULT BAD  gofmt"; bad=1; }
		(
			dir=$(mktemp -d) version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
			name="golangci-lint-$version-linux-amd64"; cd "$dir" || exit 1
			for a in "$name.tar.gz" "golangci-lint-$version-checksums.txt"; do curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$a" || exit 1; done
			grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz" || exit 1
			cd "$OLDPWD" || exit 1
			GOMEMLIMIT=9GiB "$dir/$name/golangci-lint" run --timeout=15m ./$pkg/...
		) && echo "RESULT ok   the linter" || { echo "RESULT BAD  the linter"; bad=1; }
	fi
fi
if [ "$group" = own ]; then echo "== $(date -u +%T) result: $bad"; exit $bad; fi
echo "== $(date -u +%T) $group"
go run ./scripts/ci-test --partition "$group" > "$log" 2>&1
code=$?
passed=$(grep -c -- '--- PASS' "$log")
grep -E '^(ok|FAIL|panic)|passed when rerun|rerun' "$log" | tail -40 | cut -c1-240
echo "== failed tests, with the lines before them"
grep -vE 'store_sqlite: |^=== (RUN|PAUSE|CONT)|"level":"(debug|info)"' "$log" | grep -B 40 -A 6 -- '--- FAIL' | tail -n 300
if [ "$code" = 0 ]; then
	echo "RESULT ok   $group: exit 0, $passed tests listed as passed"
else
	echo "RESULT BAD  $group: exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"
	bad=1
fi
echo "== $(date -u +%T) result: $bad"
exit $bad
