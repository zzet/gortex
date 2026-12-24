#!/usr/bin/env bash
# Three small changes on top of pull request 2802. Part 1: the store, graph and analysis packages with the changes,
# and the same packages without them for comparison if something fails. Part 2: each new test fails without its
# change and passes with it; vet and lint.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
work=${RUNNER_TEMP:-/tmp}/fixes; mkdir -p "$work"
store=internal/graph/store_sqlite
before=02e29275bbd14174db88846918ee5b29c5513b46
bad=0
if [ "${PART:-1}" = 1 ]; then
	packages="./$store ./internal/graph ./internal/graph/storetest ./internal/analysis"
	failures() { grep -hE '^\s*--- FAIL|^panic|^FAIL|^ok' "$1" | sed 's/ (.*//' | sort -u; }
	go test -timeout 60m $packages > "$work/with.txt" 2>&1
	code=$?; failures "$work/with.txt"
	if [ $code != 0 ]; then
		bad=1; grep -hE -A25 '^\s*--- FAIL|^panic|\.go:[0-9]+:[0-9]+: ' "$work/with.txt" | head -300
		names=$(grep -hoE '^--- FAIL: [^ /]+' "$work/with.txt" | sed 's/.*: //' | sort -u | paste -sd'|' -)
		if [ -n "$names" ]; then
			git worktree add -q --detach "$work/before" $before
			echo "== the failed tests without the changes:"
			(cd "$work/before" && go test -timeout 30m -run "^($names)\$" $packages 2>&1) > "$work/without.txt"; failures "$work/without.txt"
			more=$(comm -23 <(failures "$work/with.txt" | grep -E '^\s*--- FAIL|^panic') <(failures "$work/without.txt" | grep -E '^\s*--- FAIL|^panic'))
			[ -n "$more" ] || { echo 'RESULT ok   no other tests fail than without the changes'; exit 0; }
		fi
	fi
	[ $bad = 0 ] && echo 'RESULT ok   all tests of the four packages' || echo 'RESULT BAD  some tests fail'
	exit $bad
fi
run() { go test -count=1 -run "$1" ./$store > "$work/out.txt" 2>&1; }
without() { # <name> <test>
	if run "^$2\$"; then echo "RESULT BAD  $1: the test passes without the change"; bad=1
	elif grep -q "^--- FAIL: $2" "$work/out.txt"; then echo "RESULT ok   $1: the test fails without the change"; grep -vE '^\s*$|Error Trace|key_list_reads_stats_test.go:[0-9]+: (live|no stat|fresh|starved)' "$work/out.txt" | cut -c1-400 | head -25
	else echo "RESULT BAD  $1: does not build without the change"; cat "$work/out.txt" | head -30; bad=1; fi
	git checkout -q -- $store
}
plans() { # <title>: which index the reads by source and by target take under each state of the statistics
	echo "== plans: $1"; go test -count=1 -v -run '^TestKeyListReadsAndNameLookupsSeekUnderEveryStatisticsState$' ./$store 2>&1 | grep -E 'EdgesByNodeIDs|EdgeIdentitiesByNodeIDs|InDegreeForNodes|^--- ' | sed -E 's/^.*_test.go:[0-9]+: //; s/ \| CORRELATED.*//' | sort -u | cut -c1-260
}
all='^(TestKeyListReadsAndNameLookupsSeekUnderEveryStatisticsState|TestMeasuredKeyStat|TestHotspot.*|TestEditingContext.*)$'
if run "$all"; then echo 'RESULT ok   the new tests pass with the changes'; else echo 'RESULT BAD  the new tests fail'; head -120 "$work/out.txt"; bad=1; fi
plans 'with the changes'
for side in $before 137d7a34c55fbf0129f9d00a1cfa6cd587e1294d; do
	git worktree add -q --detach "$work/$side" $side || { git fetch -q --depth 1 origin $side && git worktree add -q --detach "$work/$side" $side; }
	(cd "$work/$side" && plans "$side")
done
sed -i 's/measuredKeyStat(measured, key.stat)$/measured/' $store/planner_stats.go; git diff --stat
without statistics TestKeyListReadsAndNameLookupsSeekUnderEveryStatisticsState
git show $before:$store/store_aggregators.go > $store/store_aggregators.go
without hotspots TestHotspotReadsLookUpNoTextPerEdge
git show $before:$store/file_editing_context_context.go > $store/file_editing_context_context.go
without order TestEditingContextEdgesKeepTheirOrder
go vet ./$store && echo 'RESULT ok   vet' || { echo 'RESULT BAD  vet'; bad=1; }
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 && "$(go env GOPATH)/bin/golangci-lint" run --timeout=15m ./$store/... > "$work/lint.txt" 2>&1 && echo 'RESULT ok   lint' || { echo 'RESULT BAD  lint'; tail -30 "$work/lint.txt"; bad=1; }
exit $bad
