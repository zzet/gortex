#!/usr/bin/env bash
# The tests of a small change in the build of commit layers: the packages that use it, with the runner and the settings of a pull request.
# Part 1 formats, lints and checks that the new test fails when the condition is wrong.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
groups=(own indexer:1/2 indexer:2/2 mcp)
group=${groups[$((PART - 1))]}
log=$(mktemp); bad=0; pkg=internal/indexer; file=$pkg/builder_generation.go
export TEST_RACE=true GORTEX_TEST_DEEP=1
[ "${RUNNER_OS:-}" = Windows ] && export TEST_RACE=false TEST_WINDOWS=true
if [ "$group" = own ]; then
	echo "== $(date -u +%T) compile, format and counter-checks"
	go vet ./$pkg && echo "RESULT ok   the package and its tests compile" || { echo "RESULT BAD  the package does not compile"; exit 1; }
	go test -count=1 -run '^(TestProviderBindingEndsWithTheResultTypeItRestsOn|TestResultTypesAreComparedPerDeclaration)$' ./$pkg > own.txt 2>&1 && echo "RESULT ok   the new test passes" || { echo "RESULT BAD  the new test fails"; tail -60 own.txt; bad=1; }
	counter() { # <label> <sed expression>
		cp "$file" kept.go.txt
		sed -i.bak -e "$2" "$file"; rm -f "$file.bak"
		if cmp -s "$file" kept.go.txt; then echo "RESULT BAD  $1: nothing was changed"; bad=1
		elif go test -count=1 -run '^(TestProviderBindingEndsWithTheResultTypeItRestsOn|TestResultTypesAreComparedPerDeclaration)$' ./$pkg > counter.txt 2>&1; then echo "RESULT BAD  $1: the test still passes"; bad=1
		else echo "RESULT ok   $1: the test fails, as it should"; grep -E -- '--- FAIL|got |want |count as' counter.txt | head -8 | cut -c1-260; fi
		cp kept.go.txt "$file"
	}
	counter "links through a changed result type are taken over again" 's/return uses && builderBindsUse(below.Kind)/return uses \&\& false/'
	file=$pkg/builder_semantic_delta.go
	counter "every changed declaration counts, not only another result type" 's/if fileEvidence.results.moved(node.ID, results) {/if len(results.byID) > 0 {/'
	counter "the written type is not looked at" 's/if r.written != "" && other.written != "" {/if false {/'
	counter "overloads are not looked at together" 's/return t.returning(before) < below.returning(before)/return true/'
	counter "a result type that is only written down counts" 's/!known || !declared ||/!known ||/; s/^	declared := .*/	_ = 0/'
	counter "a type parameter keeps its owner" 's/found {$/found \&\& false {/'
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
