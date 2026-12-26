#!/usr/bin/env bash
# Takes single pieces of the repairs away, one at a time, and shows which tests notice.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
git log -1 --format='tested commit %H %s' HEAD^
export CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" GORTEX_TEST_DEEP=0
try() { # name, file, old, new
	python3 - "$2" "$3" "$4" <<'PY' || { echo "RESULT $1: BAD, text not found"; return; }
import sys
p,a,b=sys.argv[1:]; s=open(p).read(); assert s.count(a)==1,(s.count(a),a); open(p,'w').write(s.replace(a,b))
PY
	local log; log=$(mktemp)
	go test -v -trimpath -count=1 -timeout 30m -run '^(TestCallsAfterTheirTargetsMoved|TestCallsDoNotStayWithTheOtherMethodOfTheName|TestCSharpCallsGoToTheInheritedMethod|TestGoCalls.*)$' ./internal/indexer/ > "$log" 2>&1; code=$?
	echo "RESULT without $1: exit $code, failed: $(grep -oE -- '--- FAIL: [^ ]+' "$log" | sort -u | cut -c11- | tr '\n' ' ')"; grep -E 'expected: |actual  : ' "$log" | cut -c1-200 | head -12
	[ "$code" = 0 ] || grep -q -- '--- FAIL' "$log" || tail -n 20 "$log"
	git checkout -q -- "$2"
}
try 'the inherited method' internal/resolver/former_target.go ' || r.inheritedMethod(e, name, []*graph.Node{target}) != nil' ''
try 'the ID without its line' internal/resolver/former_target.go 'strings.CutSuffix(idWithoutLine(link.ID), ' 'strings.CutSuffix(link.ID, '
try 'the Rust rule in one repository' internal/resolver/resolver.go 'onObject := pythonObjectReceiverCall(e) || rustCallOnValue(e)' 'onObject := pythonObjectReceiverCall(e)'
try 'the Rust rule across repositories' internal/resolver/cross_repo.go 'if pythonObjectReceiverCall(e) || rustCallOnValue(e) {' 'if pythonObjectReceiverCall(e) {'
git status --short; exit 0
